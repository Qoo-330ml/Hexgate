package server

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestAutoFillPTRSSForInstancesPersistsPasskeyAndAutoURL(t *testing.T) {
	origConfigPath := configPath
	origInvoker := ptDiscoverRSSInvoker
	t.Cleanup(func() {
		configPath = origConfigPath
		ptDiscoverRSSInvoker = origInvoker
	})

	cfgFile := filepath.Join(t.TempDir(), "config.yaml")
	configPath = cfgFile
	initial := gcfg.Config{}
	initial.Plugins.Instances = []gcfg.PluginInstance{
		{
			ID:       "pt-hdsky",
			Name:     "HDSky",
			Category: "source",
			Type:     "pt",
			Enabled:  true,
			BaseURL:  "https://hdsky.me",
			Token:    "c_secure_uid=1",
			Extra: map[string]any{
				"site_id": "hdsky",
				"driver":  "nexusphp",
				"rss_url": "",
			},
		},
		{
			ID:       "pt-audiences",
			Name:     "Audiences",
			Category: "source",
			Type:     "pt",
			Enabled:  true,
			BaseURL:  "https://audiences.me",
			Token:    "c_secure_uid=2",
			Extra: map[string]any{
				"site_id": "audiences",
				"driver":  "nexusphp",
				"rss_url": "https://audiences.me/torrentrss.php?custom=1",
			},
		},
		{
			ID:       "pt-mteam",
			Name:     "M-Team",
			Category: "source",
			Type:     "pt",
			Enabled:  true,
			BaseURL:  "https://kp.m-team.cc",
			Token:    "api-key",
			Extra: map[string]any{
				"site_id": "mteam",
				"driver":  "mteam_api",
			},
		},
	}
	if err := gcfg.Save(cfgFile, &initial); err != nil {
		t.Fatalf("save config: %v", err)
	}

	var probedMu sync.Mutex
	var probed []string
	ptDiscoverRSSInvoker = func(_ context.Context, inst gcfg.PluginInstance, _ string, _ bool) (*ptRSSDiscoverResult, error) {
		probedMu.Lock()
		probed = append(probed, inst.ID)
		probedMu.Unlock()
		pk := "0123456789abcdef0123456789abcdef"
		return &ptRSSDiscoverResult{
			Supported:  true,
			Passkey:    pk,
			AutoRSSURL: inst.BaseURL + "/torrentrss.php?ismalldescr=1&linktype=dl&passkey=" + pk + "&rows=50",
			Discovered: true,
		}, nil
	}

	filled := autoFillPTRSSForInstances(context.Background(), nil, false)
	if len(filled) != 2 {
		t.Fatalf("expected 2 filled instances (skipping mteam), got %d (probed=%v)", len(filled), probed)
	}

	reloaded, err := gcfg.Load(cfgFile)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	byID := make(map[string]gcfg.PluginInstance)
	for _, inst := range reloaded.Plugins.Instances {
		byID[inst.ID] = inst
	}

	if got := extraStringValue(byID["pt-hdsky"].Extra, "passkey"); got != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("hdsky passkey = %q, want persisted passkey", got)
	}
	if got := extraStringValue(byID["pt-hdsky"].Extra, "auto_rss_url"); got == "" {
		t.Fatalf("hdsky auto_rss_url should be persisted")
	}
	if got := extraStringValue(byID["pt-audiences"].Extra, "rss_url"); got != "https://audiences.me/torrentrss.php?custom=1" {
		t.Fatalf("custom rss_url must never be overwritten, got %q", got)
	}
	if got := extraStringValue(byID["pt-audiences"].Extra, "auto_rss_url"); got == "" {
		t.Fatalf("audiences auto_rss_url should be persisted alongside custom rss_url")
	}

	// Verify persistPTDiscoverRSSActionResult updates passkey when overwrite=true.
	resp := &vfsplugin.ActionResponse{
		OK: true,
		Data: map[string]any{
			"supported":    true,
			"passkey":      "fedcba9876543210fedcba9876543210",
			"auto_rss_url": "https://hdsky.me/torrentrss.php?passkey=fedcba9876543210fedcba9876543210",
		},
	}
	updated := persistPTDiscoverRSSActionResult(context.Background(), "pt-hdsky", resp, true)
	if updated == nil || extraStringValue(updated.Extra, "passkey") != "fedcba9876543210fedcba9876543210" {
		t.Fatalf("expected updated passkey, got %+v", updated)
	}
}
