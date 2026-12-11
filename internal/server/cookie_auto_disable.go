package server

import (
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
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
			hexlog.New("warn", "115", "115.cookie_auto_disable_failed").
				Narrative("尝试自动禁用异常 115 Cookie 账号「%s」失败", accountName).
				Group("账号", hexlog.F("名称", accountName), hexlog.F("原因", reason)).
				Error(err).
				Emit(store)
		}
		return
	}
	if disabled && store != nil {
		hexlog.New("warn", "115", "115.cookie_auto_disabled").
			Narrative("已自动禁用异常 115 Cookie 账号「%s」（原因：%s）", accountName, reason).
			Group("账号", hexlog.F("名称", accountName), hexlog.F("禁用原因", reason)).
			Emit(store)
	}
}
