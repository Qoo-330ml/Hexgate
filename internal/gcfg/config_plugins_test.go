package gcfg

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPluginInstancesNormalizedAndNoLegacyStoragesDualWrite(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	rawYAML := `plugins:
  instances:
    - name: openlist-home
      type: openlist
      enabled: true
      base_url: http://127.0.0.1:5244
      root_path: /Media
      token: tok-123
    - name: nas-dav
      type: webdav
      enabled: true
      base_url: https://dav.example.com/dav
      username: u1
      password: p1
`
	if err := os.WriteFile(cfgPath, []byte(rawYAML), 0o600); err != nil {
		t.Fatalf("write config failed: %v", err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	if len(cfg.Plugins.Instances) != 2 {
		t.Fatalf("expected 2 plugin instances, got %d", len(cfg.Plugins.Instances))
	}
	first := cfg.Plugins.Instances[0]
	if first.Type != "openlist" || first.ID != "openlist-openlist-home" || first.Name != "openlist-home" {
		t.Fatalf("unexpected normalized openlist instance: %+v", first)
	}
	if got := cfg.ActiveStoragePlugins(); len(got) != 2 || got[0].Type != "openlist" {
		t.Fatalf("expected ActiveStoragePlugins from Plugins.Instances, got %+v", got)
	}
	if cfg.FindPluginInstance("") != nil || cfg.FindStoragePluginByName("") != nil {
		t.Fatal("empty lookup must not silently fall back to first entry")
	}
}

func TestPluginHostPolicyPreservedAcrossSaveAndReload(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := &Config{
		Plugins: PluginsConfig{
			Instances: []PluginInstance{
				{
					Name:    "quark-main",
					Type:    "quark",
					Enabled: true,
					BaseURL: "https://pan.quark.cn",
					Extra:   map[string]any{"vip_mode": true},
					HostPolicy: PluginHostPolicy{
						QPS:                1.5,
						DownloadQPS:        0.8,
						MaxConcurrent:      4,
						LoadBalanceEnabled: true,
						Priority:           10,
						BoundEmbyUsers: []BoundEmbyUser{
							{ID: "emby-u1", Name: "Alice"},
							{ID: "emby-u1", Name: "Duplicate"},
						},
					},
				},
			},
		},
	}

	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	reloaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	inst := reloaded.FindPluginInstance("quark-main")
	if inst == nil {
		t.Fatal("expected quark-main to be discoverable by name")
	}
	if inst.HostPolicy.QPS != 1.5 || inst.HostPolicy.DownloadQPS != 0.8 || inst.HostPolicy.MaxConcurrent != 4 {
		t.Fatalf("unexpected host policy after reload: %+v", inst.HostPolicy)
	}
	if len(inst.HostPolicy.BoundEmbyUsers) != 1 || !inst.MatchesEmbyUser("emby-u1") {
		t.Fatalf("expected deduplicated emby binding, got %+v", inst.HostPolicy.BoundEmbyUsers)
	}
	if got := reloaded.ActiveStoragePlugins(); len(got) != 1 || got[0].Type != "quark" {
		t.Fatalf("expected ActiveStoragePlugins view for custom plugin type, got %+v", got)
	}
}
