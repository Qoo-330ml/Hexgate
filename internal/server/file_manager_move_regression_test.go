package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestMoveManagedFilesActuallyMovesInsteadOfCopying(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tmpDir := t.TempDir()
	rootDir := filepath.Join(tmpDir, "root")
	srcDir := filepath.Join(rootDir, "inbox")
	dstDir := filepath.Join(rootDir, "done")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(srcDir, "movie.mkv")
	if err := os.WriteFile(srcFile, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	origConfigPath := configPath
	t.Cleanup(func() { configPath = origConfigPath })
	configPath = filepath.Join(tmpDir, "config.yaml")
	cfg := &gcfg.Config{}
	cfg.FileManager.LocalRoots = []gcfg.FileManagerRoot{{Name: "media", Path: rootDir}}
	if err := gcfg.Save(configPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	r := gin.New()
	r.POST("/api/files/:source/move", moveManagedFiles)

	body := `{"root":"media","paths":["inbox/movie.mkv"],"destination":"done"}`
	req := httptest.NewRequest(http.MethodPost, "/api/files/local/move", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(srcFile); !os.IsNotExist(err) {
		t.Fatalf("source file still exists after move (move degraded to copy)")
	}
	dstFile := filepath.Join(dstDir, "movie.mkv")
	if _, err := os.Stat(dstFile); err != nil {
		t.Fatalf("destination file missing after move: %v", err)
	}
}
