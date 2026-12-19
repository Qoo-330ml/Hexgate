package gcfg

import (
	"testing"
	"time"
)

func TestDeepCloneConfig_PreservesTimeTimeInPluginExtra(t *testing.T) {
	ts := time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC)
	orig := &Config{
		Plugins: PluginsConfig{
			Instances: []PluginInstance{
				{
					ID:   "p1",
					Name: "test",
					Extra: map[string]any{
						"expires_at": ts,
						"nested": map[string]any{
							"checked_at": ts,
						},
					},
				},
			},
		},
	}

	cloned := cloneConfig(orig)
	got, ok := cloned.Plugins.Instances[0].Extra["expires_at"].(time.Time)
	if !ok || !got.Equal(ts) {
		t.Fatalf("cloned expires_at = %#v, want %v", cloned.Plugins.Instances[0].Extra["expires_at"], ts)
	}
	nested, _ := cloned.Plugins.Instances[0].Extra["nested"].(map[string]any)
	gotNested, ok := nested["checked_at"].(time.Time)
	if !ok || !gotNested.Equal(ts) {
		t.Fatalf("cloned nested checked_at = %#v, want %v", nested["checked_at"], ts)
	}
}
