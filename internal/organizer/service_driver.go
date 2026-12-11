package organizer

import (
	"context"
	"fmt"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/playbackstate"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type organizerRemoteDriver interface {
	ListFiles(ctx context.Context, dirID string) ([]vfs.File, error)
	MakeDir(ctx context.Context, parentID, dirName string) (*vfs.File, error)
}

type runLogContextKey struct{}

type runLogContext struct {
	TaskIndex     int
	TaskName      string
	DriverName    string
	StorageType   string
	PipelineJobID uint
	TMDBID        int
	MediaType     string
	Mode          string
}

func withRunLogContext(ctx context.Context, rc runLogContext) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, runLogContextKey{}, rc)
}

func runLogContextFrom(ctx context.Context) (runLogContext, bool) {
	if ctx == nil {
		return runLogContext{}, false
	}
	rc, ok := ctx.Value(runLogContextKey{}).(runLogContext)
	return rc, ok
}

func formatTaskLabel(index int, name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Sprintf("任务 #%d", index)
	}
	return fmt.Sprintf("%s (#%d)", name, index)
}

func formatDriveLabel(name, storageType string) string {
	name = strings.TrimSpace(name)
	storageType = strings.TrimSpace(storageType)
	if name == "" {
		return storageType
	}
	if storageType == "" {
		return name
	}
	return fmt.Sprintf("%s (%s)", name, storageType)
}

func (s *Service) buildDualDriverForTask(cfg *gcfg.Config, taskIndex int) (*dualdriver.DualDriver, error) {
	res, err := s.resolveDualDriverForTaskWithOverride(cfg, taskIndex, "")
	if err != nil {
		return nil, err
	}
	return res.Driver, nil
}

func (s *Service) buildDualDriverForTaskWithOverride(cfg *gcfg.Config, taskIndex int, overrideDriverName string) (*dualdriver.DualDriver, error) {
	res, err := s.resolveDualDriverForTaskWithOverride(cfg, taskIndex, overrideDriverName)
	if err != nil {
		return nil, err
	}
	return res.Driver, nil
}

func (s *Service) resolveDualDriverForTaskWithOverride(cfg *gcfg.Config, taskIndex int, overrideDriverName string) (*dualdriver.ResolvedDriver, error) {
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
	return res, nil
}

func (s *Service) emitEvent(ctx context.Context, ev *hexlog.Event) {
	if ev == nil {
		return
	}
	if rc, ok := runLogContextFrom(ctx); ok {
		var facts []hexlog.Fact
		if rc.TaskName != "" || rc.TaskIndex >= 0 {
			facts = append(facts, hexlog.F("任务", formatTaskLabel(rc.TaskIndex, rc.TaskName)))
		}
		if drive := formatDriveLabel(rc.DriverName, rc.StorageType); drive != "" {
			facts = append(facts, hexlog.F("存储", drive))
		}
		if rc.PipelineJobID > 0 {
			facts = append(facts, hexlog.Mono("流水线", fmt.Sprintf("#%d", rc.PipelineJobID)))
		}
		if rc.TMDBID > 0 {
			label := hexlog.MediaTypeLabel(rc.MediaType)
			facts = append(facts, hexlog.Mono("TMDB", fmt.Sprintf("%s #%d", label, rc.TMDBID)))
		}
		if rc.Mode != "" {
			facts = append(facts, hexlog.F("方式", rc.Mode))
		}
		if len(facts) > 0 {
			ev.Group("归属", facts...)
		}
	}
	if s.store != nil {
		ev.Emit(s.store)
	}
	if s.logger != nil {
		msg := ev.Message()
		switch {
		case strings.Contains(msg, "失败"):
			s.logger.Warnf("[organizer] %s", msg)
		default:
			s.logger.Infof("[organizer] %s", msg)
		}
	}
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
