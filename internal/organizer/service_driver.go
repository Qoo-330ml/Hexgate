package organizer

import (
	"context"
	"fmt"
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
	res, err := dualdriver.ResolveConfiguredDriver(cfg, requested, dualdriver.ResolveOptions{
		AllowDefault:    true,
		IsBusyAccount:   playbackstate.HasActiveAccount,
		Fallback115Name: "organizer",
	})
	if err != nil {
		return nil, err
	}
	return res.Driver, nil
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
