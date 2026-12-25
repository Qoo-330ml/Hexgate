package strm

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

func TestWriteStrmFilesDetailedParallelDeterministicOrder(t *testing.T) {
	outDir := t.TempDir()
	entries := make([]MediaEntry, 0, 20)
	for i := 0; i < 20; i++ {
		entries = append(entries, MediaEntry{
			Path:     fmt.Sprintf("root/Show/Season %d/Ep%02d.mkv", (i/5)+1, i+1),
			PickCode: fmt.Sprintf("pc_%02d", i+1),
		})
	}

	// Intentionally pass a non-mutex-protected slice logger to verify callers
	// don't need thread-safe LogFunc when WriteStrmFilesDetailed parallelizes disk IO.
	var logs []string
	created, skipped, overwritten, failed, written := WriteStrmFilesDetailed(
		"http://127.0.0.1:2083",
		"skip",
		0,
		entries,
		outDir,
		"root",
		true,
		func(format string, args ...interface{}) {
			logs = append(logs, fmt.Sprintf(format, args...))
		},
	)

	if created != 20 || skipped != 0 || overwritten != 0 || failed != 0 {
		t.Fatalf("unexpected stats: created=%d skipped=%d overwritten=%d failed=%d", created, skipped, overwritten, failed)
	}
	if len(written) != 20 || len(logs) != 20 {
		t.Fatalf("expected 20 written and 20 logs, got written=%d logs=%d", len(written), len(logs))
	}
	for i, w := range written {
		if w.SourcePath != entries[i].Path {
			t.Fatalf("order mismatch at %d: got %q want %q", i, w.SourcePath, entries[i].Path)
		}
	}

	// Second run in skip mode should skip all 20 unchanged files.
	created2, skipped2, overwritten2, failed2, written2 := WriteStrmFilesDetailed(
		"http://127.0.0.1:2083",
		"skip",
		0,
		entries,
		outDir,
		"root",
		true,
		func(string, ...interface{}) {},
	)
	if created2 != 0 || skipped2 != 20 || overwritten2 != 0 || failed2 != 0 || len(written2) != 0 {
		t.Fatalf("unexpected second run stats: created=%d skipped=%d overwritten=%d failed=%d written=%d",
			created2, skipped2, overwritten2, failed2, len(written2))
	}
}

type non115MetadataDriver struct {
	baseURL string
}

func (d *non115MetadataDriver) Kind() vfs.Kind { return vfs.KindWebDAV }
func (d *non115MetadataDriver) GetFileByPath(context.Context, string) (*vfs.File, error) {
	return nil, fmt.Errorf("unexpected GetFileByPath")
}
func (d *non115MetadataDriver) ListFiles(context.Context, string) ([]vfs.File, error) {
	return nil, fmt.Errorf("unexpected ListFiles")
}
func (d *non115MetadataDriver) DownloadInfo(_ context.Context, pickCode string) (*vfs.DownloadInfo, error) {
	return &vfs.DownloadInfo{URL: d.baseURL + "/" + pickCode}, nil
}

func TestDownloadMetadataFilesNon115RunsConcurrently(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(40 * time.Millisecond)
		_, _ = w.Write([]byte("poster-" + r.URL.Path))
	}))
	defer srv.Close()

	outDir := t.TempDir()
	files := make([]MediaEntry, 0, 4)
	for i := 0; i < 4; i++ {
		files = append(files, MediaEntry{
			Path:     fmt.Sprintf("root/Movie%d/poster.jpg", i),
			PickCode: fmt.Sprintf("p%d", i),
		})
	}

	start := time.Now()
	var logs []string
	downloaded, skipped, overwritten, failed := DownloadMetadataFiles(
		context.Background(),
		&non115MetadataDriver{baseURL: srv.URL},
		0,
		files,
		outDir,
		"root",
		func(format string, args ...interface{}) {
			logs = append(logs, fmt.Sprintf(format, args...))
		},
	)
	elapsed := time.Since(start)

	if downloaded != 4 || skipped != 0 || overwritten != 0 || failed != 0 {
		t.Fatalf("unexpected stats: downloaded=%d skipped=%d overwritten=%d failed=%d", downloaded, skipped, overwritten, failed)
	}
	// Sequential 1 QPS would take >= 3 seconds; 4 concurrent workers should finish well under 1 second.
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("expected concurrent non-115 metadata downloads without 1 QPS throttle, took %v", elapsed)
	}
	if len(logs) != 4 {
		t.Fatalf("expected 4 log lines, got %d", len(logs))
	}
	raw, err := os.ReadFile(filepath.Join(outDir, "Movie0", "poster.jpg"))
	if err != nil || string(raw) != "poster-/p0" {
		t.Fatalf("unexpected downloaded file content: %q err=%v", string(raw), err)
	}
}
