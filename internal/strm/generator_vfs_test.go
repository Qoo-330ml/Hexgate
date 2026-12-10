package strm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestGenerateForPathWithOpenListStorageEmitsStorageSTRM(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/fs/get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{"name": "Movies", "is_dir": true},
			})
		case "/api/fs/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{
					"content": []map[string]any{
						{"name": "Dune (2021).mkv", "size": 2048, "is_dir": false},
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "message": "not found"})
		}
	}))
	defer srv.Close()

	dd, err := dualdriver.NewPluginInstanceDualDriver(gcfg.PluginInstance{
		Name:    "quark-openlist",
		Type:    "openlist",
		Enabled: true,
		BaseURL: srv.URL,
		Token:   "tok",
	})
	if err != nil {
		t.Fatalf("NewPluginInstanceDualDriver failed: %v", err)
	}

	outDir := t.TempDir()
	stats, err := GenerateForPath(context.Background(), dd, "/Movies", outDir, TaskConfig{
		Name:        "Quark Movies",
		Path:        "/Movies",
		Mode:        "overwrite",
		StrmFormat:  "pickcode",
		StorageName: "quark-openlist",
		StorageType: "openlist",
	}, GenConfig{
		RedirectHost: "http://127.0.0.1:2083",
		MediaExtMap:  map[string]bool{".mkv": true},
	}, func(string, ...interface{}) {})
	if err != nil {
		t.Fatalf("GenerateForPath failed: %v", err)
	}
	if stats.Created != 1 || stats.MediaTotal != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	strmPath := filepath.Join(outDir, "Dune (2021).strm")
	raw, err := os.ReadFile(strmPath)
	if err != nil {
		t.Fatalf("read strm file failed: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, "/strm/api/302?storage=quark-openlist&path=") || !strings.Contains(got, "Dune%20%282021%29.mkv") {
		t.Fatalf("unexpected strm content: %q", got)
	}
	if strings.Contains(got, "pickcode=") {
		t.Fatalf("non-115 storage STRM should not emit 115 pickcode query: %q", got)
	}
}
