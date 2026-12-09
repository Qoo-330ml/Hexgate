package organizer

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/playbackstate"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type organizerRemoteDriver interface {
	ListFiles(ctx context.Context, dirID string) ([]vfs.File, error)
	MakeDir(ctx context.Context, parentID, dirName string) (*vfs.File, error)
}

func (s *Service) buildDualDriverForTask(cfg *gcfg.Config, taskIndex int) (*dualdriver.DualDriver, error) {
	return s.buildDualDriverForTaskWithOverride(cfg, taskIndex, "")
}

func (s *Service) buildDualDriverForTaskWithOverride(cfg *gcfg.Config, taskIndex int, overrideDriverName string) (*dualdriver.DualDriver, error) {
	task := cfg.Organizer.Tasks[taskIndex]
	requested := strings.TrimSpace(overrideDriverName)
	if requested == "" {
		requested = strings.TrimSpace(task.DriverName)
	}
	if strings.HasPrefix(requested, "storage:") {
		requested = strings.TrimSpace(strings.TrimPrefix(requested, "storage:"))
	} else if strings.HasPrefix(requested, "plugin:") {
		requested = strings.TrimSpace(strings.TrimPrefix(requested, "plugin:"))
	} else if strings.HasPrefix(requested, "cookie:") {
		rawIdx := strings.TrimSpace(strings.TrimPrefix(requested, "cookie:"))
		if idx, err := strconv.Atoi(rawIdx); err == nil && idx >= 0 && idx < len(cfg.Cookies.MainCookies) {
			requested = strings.TrimSpace(cfg.Cookies.MainCookies[idx].Name)
		}
	}

	// 优先按名称或 ID 匹配统一插件实例（保留 HostPolicy 和 Extra）。
	if requested != "" {
		if inst := cfg.FindPluginInstance(requested); inst != nil && gcfg.NormalizePluginStorageType(inst.Type) != "115" {
			dd, err := dualdriver.NewPluginInstanceDualDriver(*inst)
			if err != nil {
				return nil, fmt.Errorf("初始化网盘存储失败 [%s]: %w", requested, err)
			}
			if err := dd.LoginCheck(); err != nil {
				return nil, fmt.Errorf("网盘存储连接检查失败 [%s]: %w", requested, err)
			}
			return dd, nil
		}
		if storage := cfg.FindStorageByName(requested); storage != nil && strings.EqualFold(strings.TrimSpace(storage.Name), requested) {
			dd, err := dualdriver.NewStorageDualDriver(*storage)
			if err != nil {
				return nil, fmt.Errorf("初始化网盘存储失败 [%s]: %w", requested, err)
			}
			if err := dd.LoginCheck(); err != nil {
				return nil, fmt.Errorf("网盘存储连接检查失败 [%s]: %w", requested, err)
			}
			return dd, nil
		}
	}

	ref := cfg.FindIdleDualDriverByName(requested, playbackstate.HasActiveAccount)
	if ref != nil && ref.Cookie != nil && strings.TrimSpace(ref.Cookie.Cookie) != "" {
		cookieName := strings.TrimSpace(ref.Cookie.Name)
		if cookieName == "" {
			cookieName = "organizer"
		}
		dd, err := dualdriver.NewCookie115DualDriver(cookieName, ref.Cookie.Cookie, cfg.Cookies.QPS, "")
		if err != nil {
			return nil, err
		}
		if err := dd.LoginCheck(); err != nil {
			return nil, fmt.Errorf("Cookie 登录失败 [%s]: %w", cookieName, err)
		}
		return dd, nil
	}

	// 未指定驱动名且无可用 115 Cookie 时，回落到首个已启用的 WebDAV / OpenList 存储。
	if requested == "" {
		if storage := cfg.FindStorageByName(""); storage != nil {
			dd, err := dualdriver.NewStorageDualDriver(*storage)
			if err != nil {
				return nil, fmt.Errorf("初始化默认网盘存储失败 [%s]: %w", storage.Name, err)
			}
			if err := dd.LoginCheck(); err != nil {
				return nil, fmt.Errorf("默认网盘存储连接检查失败 [%s]: %w", storage.Name, err)
			}
			return dd, nil
		}
	}

	if requested != "" {
		return nil, fmt.Errorf("识别整理任务指定的网盘驱动不可用: %s", task.DriverName)
	}
	return nil, fmt.Errorf("识别整理需要可用的 115 账号或 WebDAV/OpenList 网盘存储")
}

func (s *Service) log(level, format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	if s.store != nil {
		s.store.LogSystem(level, "organizer", msg)
	}
	if s.logger != nil {
		switch level {
		case "error":
			s.logger.Errorf("[organizer] %s", msg)
		case "warn":
			s.logger.Warnf("[organizer] %s", msg)
		default:
			s.logger.Infof("[organizer] %s", msg)
		}
	}
}
