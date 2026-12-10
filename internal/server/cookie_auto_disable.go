package server

import (
	"fmt"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func initCookieAutoDisable() {}

func disable115Cookie(accountName, reason string) {
	accountName = strings.TrimSpace(accountName)
	if accountName == "" {
		return
	}
	disabled := false
	if err := gcfg.Update(configPath, func(cfg *gcfg.Config) error {
		activeMain := 0
		for _, mc := range cfg.Cookies.MainCookies {
			if mc.Enabled && strings.TrimSpace(mc.Cookie) != "" {
				activeMain++
			}
		}
		for i := range cfg.Cookies.MainCookies {
			if cfg.Cookies.MainCookies[i].Enabled && cfg.Cookies.MainCookies[i].Name == accountName {
				if activeMain <= 1 {
					return nil
				}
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
			store.LogSystem("warn", "115", fmt.Sprintf("自动禁用 115 Cookie 失败 | 账号=%s | 错误=%v", accountName, err))
		}
		return
	}
	if disabled && store != nil {
		store.LogSystem("warn", "115", fmt.Sprintf("已自动禁用 115 Cookie | 账号=%s | 原因=%s", accountName, reason))
	}
}
