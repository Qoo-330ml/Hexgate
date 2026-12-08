package server

import (
	"fmt"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/driver115"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func initCookieAutoDisable() {
	driver115.SetCookieFailureHandler(disable115Cookie)
}

func disable115Cookie(accountName, reason string) {
	accountName = strings.TrimSpace(accountName)
	if accountName == "" {
		return
	}
	disabled := false
	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		for i := range cfg.Cookies.MainCookies {
			if cfg.Cookies.MainCookies[i].Enabled && cfg.Cookies.MainCookies[i].Name == accountName {
				cfg.Cookies.MainCookies[i].Enabled = false
				disabled = true
				return nil
			}
		}
		for i := range cfg.Cookies.GuestCookies {
			if cfg.Cookies.GuestCookies[i].Enabled && cfg.Cookies.GuestCookies[i].Name == accountName {
				cfg.Cookies.GuestCookies[i].Enabled = false
				disabled = true
				return nil
			}
		}
		return nil
	}); err != nil {
		if store != nil {
			store.LogSystem("warn", "115", fmt.Sprintf("自动禁用 Cookie 失败 [%s]: %v", accountName, err))
		}
		return
	}
	if disabled && store != nil {
		store.LogSystem("warn", "115", fmt.Sprintf("已自动禁用 Cookie [%s]: %s", accountName, reason))
	}
}
