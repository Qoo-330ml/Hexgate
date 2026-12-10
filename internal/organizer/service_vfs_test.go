package organizer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"gopkg.in/yaml.v3"
)

func TestBuildDualDriverForTaskUsesConfiguredStorageEntry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 200,
			"data": map[string]any{"content": []any{}},
		})
	}))
	defer srv.Close()

	cfg := &gcfg.Config{
		Plugins: gcfg.PluginsConfig{
			Instances: []gcfg.PluginInstance{
				{
					ID:       "openlist-my-openlist",
					Name:     "my-openlist",
					Type:     "openlist",
					Category: "storage",
					Enabled:  true,
					BaseURL:  srv.URL,
					Token:    "secret-tok",
				},
			},
		},
		Organizer: gcfg.OrganizerConfig{
			Tasks: []gcfg.OrganizerTask{
				{
					Name:       "Organize OpenList",
					Enabled:    true,
					DriverName: "my-openlist",
				},
			},
		},
	}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal yaml: %v", err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, raw, 0644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	svc := NewService(cfgPath, nil, nil)
	drv, err := svc.buildDualDriverForTask(cfg, 0)
	if err != nil {
		t.Fatalf("buildDualDriverForTask failed: %v", err)
	}
	if drv.HasCookie() || !drv.HasStorage() || drv.GetAccountName() != "my-openlist" {
		t.Fatalf("unexpected driver returned: cookie=%v storage=%v name=%q", drv.HasCookie(), drv.HasStorage(), drv.GetAccountName())
	}
}

func TestMoveCachedPathUpdatesSlashIDsForPathBasedVFS(t *testing.T) {
	cache := newOrganizerPathCache(nil)
	file := &vfs.File{
		ID:        "/Incoming/OldShow",
		CID:       "/Incoming",
		Name:      "OldShow",
		PickCode:  "/Incoming/OldShow",
		IsDirFlag: 1,
	}
	child := &vfs.File{
		ID:       "/Incoming/OldShow/ep1.mkv",
		CID:      "/Incoming/OldShow",
		Name:     "ep1.mkv",
		PickCode: "/Incoming/OldShow/ep1.mkv",
	}
	cache.cacheFile("Incoming/OldShow", file)
	cache.cacheFile("Incoming/OldShow/ep1.mkv", child)

	file.Name = "NewShow (2025)"
	cache.moveCachedPath("Incoming/OldShow", "Incoming/NewShow (2025)", file)

	got := cache.getFile("Incoming/NewShow (2025)")
	if got == nil || got.ID != "/Incoming/NewShow (2025)" {
		t.Fatalf("expected updated slash ID, got %+v", got)
	}
	if stale := cache.getFile("Incoming/OldShow/ep1.mkv"); stale != nil {
		t.Fatalf("expected stale child entry to be evicted after directory rename, got %+v", stale)
	}
}
