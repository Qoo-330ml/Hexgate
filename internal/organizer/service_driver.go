package organizer

import (
	"context"
	"fmt"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/driver115"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/playbackstate"
)

type organizerRemoteDriver interface {
	ListFiles(ctx context.Context, dirID string) ([]models.File, error)
	MakeDir(ctx context.Context, parentID, dirName string) (*models.File, error)
}

func (s *Service) buildDualDriverForTask(cfg *gcfg.Config, taskIndex int) (*dualdriver.DualDriver, error) {
	task := cfg.Organizer.Tasks[taskIndex]
	requested := strings.TrimSpace(task.DriverName)

	// 优先按名称匹配配置的非 115 网盘存储（WebDAV / OpenList）。
	if requested != "" {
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
		cookieDrv := &driver115.Driver115{}
		cookieDrv.SetAccountName(cookieName)
		cookieDrv.FromJSON([]byte(`{"cookie":"` + ref.Cookie.Cookie + `"}`))
		if err := cookieDrv.LoginCheck(); err != nil {
			return nil, fmt.Errorf("Cookie 登录失败 [%s]: %w", cookieName, err)
		}

		dd := dualdriver.NewDualDriver(cookieDrv)
		dd.SetQPS(cfg.Cookies.QPS)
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
