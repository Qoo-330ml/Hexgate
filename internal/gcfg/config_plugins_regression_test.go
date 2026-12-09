package gcfg

import "testing"

func TestChineseStorageInstanceIDsDoNotCollideAndDeletionDoesNotResurrect(t *testing.T) {
	cfg := &Config{
		Storages: []StorageEntry{
			{Name: "家里NAS", Type: "webdav", Enabled: true, BaseURL: "https://home.example/dav"},
			{Name: "公司NAS", Type: "webdav", Enabled: true, BaseURL: "https://work.example/dav"},
		},
	}
	cfg.applyPluginDefaultsAndMigrate()

	if len(cfg.Plugins.Instances) != 2 {
		t.Fatalf("expected 2 migrated instances, got %d", len(cfg.Plugins.Instances))
	}
	if cfg.Plugins.Instances[0].ID == cfg.Plugins.Instances[1].ID {
		t.Fatalf("Chinese storage names collided to the same ID: %q", cfg.Plugins.Instances[0].ID)
	}
	if !cfg.Plugins.Migrated {
		t.Fatalf("expected Plugins.Migrated to be true after migration")
	}

	// Clearing all instances while legacy Storages is still present in payload must NOT resurrect them.
	cfg.Plugins.Instances = nil
	cfg.applyPluginDefaultsAndMigrate()
	if len(cfg.Plugins.Instances) != 0 || len(cfg.Storages) != 0 {
		t.Fatalf("deleted instances resurrected: instances=%d storages=%d", len(cfg.Plugins.Instances), len(cfg.Storages))
	}
}

func TestPluginInstanceIDDeduplicationNoCollisionWithExistingSuffix(t *testing.T) {
	cfg := &Config{
		Plugins: PluginsConfig{
			Migrated: true,
			Instances: []PluginInstance{
				{ID: "webdav-a", Name: "a1", Type: "webdav", Enabled: true, BaseURL: "https://1.example"},
				{ID: "webdav-a", Name: "a2", Type: "webdav", Enabled: true, BaseURL: "https://2.example"},
				{ID: "webdav-a-2", Name: "a3", Type: "webdav", Enabled: true, BaseURL: "https://3.example"},
			},
		},
	}
	cfg.applyPluginDefaultsAndMigrate()

	seen := map[string]bool{}
	for _, inst := range cfg.Plugins.Instances {
		if seen[inst.ID] {
			t.Fatalf("duplicate plugin instance ID produced: %q (%+v)", inst.ID, cfg.Plugins.Instances)
		}
		seen[inst.ID] = true
	}
}
