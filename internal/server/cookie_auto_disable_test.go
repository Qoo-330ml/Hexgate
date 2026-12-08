package server

import (
	"path/filepath"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestDisable115CookieByName(t *testing.T) {
	oldConfigPath := configPath
	configPath = filepath.Join(t.TempDir(), "config.yaml")
	t.Cleanup(func() { configPath = oldConfigPath })

	if err := gcfg.Save(configPath, &gcfg.Config{
		Cookies: gcfg.CookiesConfig{
			MainCookies: []gcfg.CookieEntry{
				{Name: "bad", Enabled: true, Cookie: "UID=1; CID=2; SEID=3"},
				{Name: "good", Enabled: true, Cookie: "UID=4; CID=5; SEID=6"},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	disable115Cookie("bad", "HTTP 405 阿里云阻断页")

	cfg, err := gcfg.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Cookies.MainCookies[0].Enabled {
		t.Fatal("bad cookie still enabled")
	}
	if !cfg.Cookies.MainCookies[1].Enabled {
		t.Fatal("good cookie was disabled")
	}
}
