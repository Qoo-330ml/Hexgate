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
