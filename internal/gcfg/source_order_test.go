package gcfg

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestNormalizeAndApplySourceOrder(t *testing.T) {
	got := NormalizeSourceOrder([]string{"  pt-mteam ", "hexpool_rapid", "HEXPOOL", "tg-1", "", "PT-MTEAM"})
	want := []string{"pt-mteam", "hexpool", "tg-1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeSourceOrder = %v, want %v", got, want)
	}

	cfg := &Config{
		Plugins: PluginsConfig{
			Instances: []PluginInstance{
				{ID: "ol-1", Name: "OpenList", Type: "openlist", Category: "storage", Enabled: true},
				{ID: "tg-1", Name: "TG", Type: "tg", Category: "source", Enabled: true},
				{ID: "pt-mteam", Name: "M-Team", Type: "pt", Category: "source", Enabled: true},
				{ID: "qb-1", Name: "qB", Type: "qbittorrent", Category: "downloader", Enabled: true},
				{ID: "tmdb-1", Name: "TMDB Source", Type: "tmdbsrc", Category: "source", Enabled: true},
			},
		},
	}

	order := ApplySourceOrderToConfig(cfg, []string{"tmdb-1", "hexpool_rapid", "pt-mteam"})
	if !reflect.DeepEqual(order, []string{"tmdb-1", "hexpool", "pt-mteam"}) {
		t.Fatalf("ApplySourceOrderToConfig returned %v", order)
	}
	if !reflect.DeepEqual(cfg.Subscription.SourceOrder, []string{"tmdb-1", "hexpool", "pt-mteam"}) {
		t.Fatalf("cfg.Subscription.SourceOrder = %v", cfg.Subscription.SourceOrder)
	}

	// Non-source plugins must remain in place; source instances must be reordered (unlisted appended at end).
	var ids []string
	for _, inst := range cfg.Plugins.Instances {
		ids = append(ids, inst.ID)
	}
	wantInstances := []string{"ol-1", "tmdb-1", "pt-mteam", "qb-1", "tg-1"}
	if !reflect.DeepEqual(ids, wantInstances) {
		t.Fatalf("reordered instances = %v, want %v", ids, wantInstances)
	}

	activeSources := cfg.ActivePluginInstancesByCategory("source")
	var activeIDs []string
	for _, inst := range activeSources {
		activeIDs = append(activeIDs, inst.ID)
	}
	if !reflect.DeepEqual(activeIDs, []string{"tmdb-1", "pt-mteam", "tg-1"}) {
		t.Fatalf("ActivePluginInstancesByCategory(source) = %v, want [tmdb-1 pt-mteam tg-1]", activeIDs)
	}

	// Save & Load roundtrip preserves Subscription.SourceOrder.
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	reloaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !reflect.DeepEqual(reloaded.Subscription.SourceOrder, []string{"tmdb-1", "hexpool", "pt-mteam"}) {
		t.Fatalf("reloaded SourceOrder = %v", reloaded.Subscription.SourceOrder)
	}

	// RemoveFromSourceOrder drops both canonical and alias forms.
	reloaded.Subscription.SourceOrder = RemoveFromSourceOrder(reloaded.Subscription.SourceOrder, "hexpool")
	if !reflect.DeepEqual(reloaded.Subscription.SourceOrder, []string{"tmdb-1", "pt-mteam"}) {
		t.Fatalf("after RemoveFromSourceOrder = %v", reloaded.Subscription.SourceOrder)
	}
}
