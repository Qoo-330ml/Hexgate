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
	var cookieName string
	var cookieValue string
	task := cfg.Organizer.Tasks[taskIndex]
	if strings.TrimSpace(task.DriverName) != "" {
		ref := cfg.FindIdleDualDriverByName(task.DriverName, playbackstate.HasActiveAccount)
		if ref == nil || ref.Cookie == nil || strings.TrimSpace(ref.Cookie.Cookie) == "" {
			return nil, fmt.Errorf("识别整理任务指定的 Cookie 账号不可用: %s", task.DriverName)
		}
		cookieName = strings.TrimSpace(ref.Cookie.Name)
		cookieValue = ref.Cookie.Cookie
	} else {
		ref := cfg.FindIdleDualDriverByName("", playbackstate.HasActiveAccount)
		if ref == nil || ref.Cookie == nil || strings.TrimSpace(ref.Cookie.Cookie) == "" {
			return nil, fmt.Errorf("识别整理需要可用的 Cookie 账号")
		}
		cookieName = strings.TrimSpace(ref.Cookie.Name)
		cookieValue = ref.Cookie.Cookie
	}
	if cookieName == "" {
		cookieName = "organizer"
	}

	cookieDrv := &driver115.Driver115{}
	cookieDrv.SetAccountName(cookieName)
	cookieDrv.FromJSON([]byte(`{"cookie":"` + cookieValue + `"}`))
	if err := cookieDrv.LoginCheck(); err != nil {
		return nil, fmt.Errorf("Cookie 登录失败 [%s]: %w", cookieName, err)
	}

	dd := dualdriver.NewDualDriver(cookieDrv)
	dd.SetQPS(cfg.Cookies.QPS)
	return dd, nil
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
