package upload

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"
)

func TestWatcherQueuesTaskWhenCreatedDirectoryContainsFiles(t *testing.T) {
	root := t.TempDir()
	createdDir := filepath.Join(root, "tv", "姐姐当家")
	seasonDir := filepath.Join(createdDir, "Season 2")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seasonDir, "episode.mkv"), []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	config := fmt.Sprintf("upload:\n  tasks:\n    - name: upload\n      enabled: true\n      local_path: %q\n      watch: true\n", root)
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	fw, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer fw.Close()

	w := NewWatcher(configPath, zap.NewNop().Sugar(), nil)
	w.fw = fw
	w.running = true
	w.handleEvent(fsnotify.Event{Name: createdDir, Op: fsnotify.Create})

	w.mu.Lock()
	_, queued := w.pending[0]
	w.mu.Unlock()
	if !queued {
		t.Fatal("created directory should queue its upload task")
	}

	watched := map[string]bool{}
	for _, path := range fw.WatchList() {
		watched[path] = true
	}
	if !watched[createdDir] || !watched[seasonDir] {
		t.Fatalf("created directory tree was not fully watched: %#v", watched)
	}
}

func TestWatcherIgnoresUploadManifestAndTempFiles(t *testing.T) {
	root := t.TempDir()
	ignoredPaths := []string{
		filepath.Join(root, uploadManifestFileName),
		filepath.Join(root, uploadManifestFileName+".tmp"),
		filepath.Join(root, ".DS_Store"),
		filepath.Join(root, "._movie.mkv"),
		filepath.Join(root, "movie.mkv.!qB"),
		filepath.Join(root, "video.mp4.part"),
		filepath.Join(root, "episode.mkv.crdownload"),
		filepath.Join(root, "episode.mkv.aria2"),
	}
	for _, p := range ignoredPaths {
		if err := os.WriteFile(p, []byte("tmp"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	config := fmt.Sprintf("upload:\n  tasks:\n    - name: upload\n      enabled: true\n      local_path: %q\n      watch: true\n", root)
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	w := NewWatcher(configPath, zap.NewNop().Sugar(), nil)
	for _, p := range ignoredPaths {
		w.handleEvent(fsnotify.Event{Name: p, Op: fsnotify.Create})
		w.handleEvent(fsnotify.Event{Name: p, Op: fsnotify.Write})
	}

	w.mu.Lock()
	pendingCount := len(w.pending)
	w.mu.Unlock()
	if pendingCount != 0 {
		t.Fatalf("ignored manifest/temp files should not queue upload task, got pending=%d", pendingCount)
	}
}

func TestWatcherQueuesAllMatchingTasks(t *testing.T) {
	root := t.TempDir()
	filePath := filepath.Join(root, "movie.mkv")
	if err := os.WriteFile(filePath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join(t.TempDir(), "config.yaml")
	config := fmt.Sprintf(`upload:
  tasks:
    - name: task-115
      enabled: true
      local_path: %q
      watch: true
    - name: task-openlist
      enabled: true
      local_path: %q
      watch: true
`, root, root)
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	w := NewWatcher(configPath, zap.NewNop().Sugar(), nil)
	w.handleEvent(fsnotify.Event{Name: filePath, Op: fsnotify.Create})

	w.mu.Lock()
	_, q0 := w.pending[0]
	_, q1 := w.pending[1]
	w.mu.Unlock()
	if !q0 || !q1 {
		t.Fatalf("expected both matching watch tasks to be queued, got q0=%v q1=%v", q0, q1)
	}
}
