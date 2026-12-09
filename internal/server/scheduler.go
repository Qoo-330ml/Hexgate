package server

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

type scheduledTaskMeta struct {
	Name  string
	Order int
}

type scheduledTaskView struct {
	ID     int       `json:"id"`
	Name   string    `json:"name"`
	NextAt time.Time `json:"next_at"`
	Order  int       `json:"-"`
}

func initCronScheduler() {
	cronScheduler = cron.New(cron.WithSeconds())
	cronScheduler.Start()
	reloadCronScheduler()
}

func resetScheduledTaskMeta() {
	cronSchedulerMetaMu.Lock()
	cronSchedulerMeta = make(map[cron.EntryID]scheduledTaskMeta)
	cronSchedulerMetaMu.Unlock()
}

func rememberScheduledTask(id cron.EntryID, name string) {
	cronSchedulerMetaMu.Lock()
	defer cronSchedulerMetaMu.Unlock()
	if cronSchedulerMeta == nil {
		cronSchedulerMeta = make(map[cron.EntryID]scheduledTaskMeta)
	}
	cronSchedulerMeta[id] = scheduledTaskMeta{Name: name, Order: len(cronSchedulerMeta)}
}

func listScheduledTasks() []scheduledTaskView {
	if cronScheduler == nil {
		return nil
	}
	entries := cronScheduler.Entries()

	cronSchedulerMetaMu.Lock()
	metas := make(map[cron.EntryID]scheduledTaskMeta, len(cronSchedulerMeta))
	for id, meta := range cronSchedulerMeta {
		metas[id] = meta
	}
	cronSchedulerMetaMu.Unlock()

	tasks := make([]scheduledTaskView, 0, len(entries))
	for _, entry := range entries {
		meta, ok := metas[entry.ID]
		if !ok || entry.Next.IsZero() {
			continue
		}
		tasks = append(tasks, scheduledTaskView{
			ID:     int(entry.ID),
			Name:   meta.Name,
			NextAt: entry.Next,
			Order:  meta.Order,
		})
	}
	sort.SliceStable(tasks, func(i, j int) bool {
		if tasks[i].NextAt.Equal(tasks[j].NextAt) {
			return tasks[i].Order < tasks[j].Order
		}
		return tasks[i].NextAt.Before(tasks[j].NextAt)
	})
	return tasks
}

func runScheduledTaskNow(id cron.EntryID) bool {
	if cronScheduler == nil {
		return false
	}
	entry := cronScheduler.Entry(id)
	if !entry.Valid() || entry.WrappedJob == nil {
		return false
	}
	go entry.WrappedJob.Run()
	return true
}

var cronSchedulerReloadMu sync.Mutex

func reloadCronScheduler() {
	cronSchedulerReloadMu.Lock()
	defer cronSchedulerReloadMu.Unlock()

	if cronScheduler == nil {
		return
	}

	for _, entry := range cronScheduler.Entries() {
		cronScheduler.Remove(entry.ID)
	}
	resetScheduledTaskMeta()

	cfg, err := gcfg.Load(configPath)
	if err != nil {
		logger.Warnf("加载配置失败，无法设置定时任务: %v", err)
		return
	}

	for i, task := range cfg.Strm.Tasks {
		if !task.Enabled || !task.Schedule || task.CronExpr == "" {
			continue
		}

		taskIndex := i
		cronExpr := task.CronExpr

		if len(strings.Fields(cronExpr)) == 5 {
			cronExpr = "0 " + cronExpr
		}

		id, err := cronScheduler.AddFunc(cronExpr, func() {
			cronCfg, cronErr := gcfg.Load(configPath)
			if cronErr != nil {
				store.LogSystem("error", "strm", fmt.Sprintf("定时任务 #%d 加载配置失败: %v", taskIndex, cronErr))
				return
			}
			if missing := cronCfg.CheckStrmReady(); len(missing) > 0 {
				msg := "定时任务 #%d 跳过：系统设置未完成 - " + strings.Join(missing, "；")
				store.LogSystem("warn", "strm", fmt.Sprintf(msg, taskIndex))
				return
			}

			strmMu.Lock()
			if strmRunning {
				strmMu.Unlock()
				store.LogSystem("warn", "strm", fmt.Sprintf("定时任务 #%d 跳过：已有 STRM 生成任务正在运行", taskIndex))
				return
			}
			ctx, cancel := context.WithCancel(context.Background())
			strmRunning = true
			strmTaskIdx = taskIndex
			strmCancel = cancel
			strmMu.Unlock()

			store.LogSystem("info", "strm", fmt.Sprintf("定时任务 #%d 已触发 (cron: %s)", taskIndex, cronExpr))
			go runScheduledStrmGeneration(ctx, taskIndex)
		})

		if err != nil {
			store.LogSystem("error", "strm", fmt.Sprintf("定时任务 #%d cron 表达式无效 (%s): %v", i, task.CronExpr, err))
			continue
		}

		logger.Infof("已注册 STRM 定时任务 #%d: %s (entryID: %d)", i, cronExpr, id)
		name := strings.TrimSpace(task.Name)
		if name == "" {
			name = fmt.Sprintf("任务 #%d", i+1)
		}
		rememberScheduledTask(id, "STRM: "+name)
	}

	for i, task := range cfg.Organizer.Tasks {
		if !task.Enabled || !task.Schedule || task.CronExpr == "" {
			continue
		}

		taskIndex := i
		cronExpr := task.CronExpr
		if len(strings.Fields(cronExpr)) == 5 {
			cronExpr = "0 " + cronExpr
		}

		id, err := cronScheduler.AddFunc(cronExpr, func() {
			if orgService == nil {
				store.LogSystem("error", "organizer", "定时任务跳过：识别整理服务未初始化")
				return
			}
			store.LogSystem("info", "organizer", fmt.Sprintf("定时任务 #%d 已触发 (cron: %s)", taskIndex, cronExpr))
			if err := orgService.RunTaskAsync(taskIndex); err != nil {
				store.LogSystem("warn", "organizer", fmt.Sprintf("定时任务 #%d 跳过: %v", taskIndex, err))
			}
		})
		if err != nil {
			store.LogSystem("error", "organizer", fmt.Sprintf("定时任务 #%d cron 表达式无效 (%s): %v", i, task.CronExpr, err))
			continue
		}
		logger.Infof("已注册识别整理定时任务 #%d: %s (entryID: %d)", i, cronExpr, id)
		name := strings.TrimSpace(task.Name)
		if name == "" {
			name = fmt.Sprintf("任务 #%d", i+1)
		}
		rememberScheduledTask(id, "识别整理: "+name)
	}

	if cfg.Cookies.SignInEnabled {
		signInCronExpr := "0 0 8 * * *"
		signInEntryID, signInErr := cronScheduler.AddFunc(signInCronExpr, func() {
			signInCfg, signInCfgErr := gcfg.Load(configPath)
			if signInCfgErr != nil {
				store.LogSystem("error", "115", fmt.Sprintf("自动签到加载配置失败: %v", signInCfgErr))
				return
			}
			if !signInCfg.Cookies.SignInEnabled {
				return
			}
			activeCookies := signInCfg.ActiveAllCookies()
			activeCookies = unique115SignInCookiesByUserID(activeCookies)
			if len(activeCookies) == 0 {
				store.LogSystem("warn", "115", "自动签到跳过：没有可用的 Cookie")
				return
			}
			for _, cookieEntry := range activeCookies {
				d, err := dualdriver.NewCookie115DualDriver(cookieEntry.Name, cookieEntry.Cookie, signInCfg.Cookies.QPS, "")
				if err != nil {
					store.LogSystem("warn", "115", fmt.Sprintf("自动签到失败 [%s]: %v", cookieEntry.Name, err))
					continue
				}
				result, err := d.SignIn(context.Background())
				if err != nil {
					store.LogSystem("warn", "115", fmt.Sprintf("自动签到失败 [%s]: %v", cookieEntry.Name, err))
					continue
				}
				if !result.Success {
					store.LogSystem("warn", "115", fmt.Sprintf("自动签到失败 [%s]: %s", cookieEntry.Name, result.Msg))
					continue
				}
				store.LogSystem("success", "115", fmt.Sprintf("自动签到成功 [%s]: %s", cookieEntry.Name, result.Msg))
			}
		})
		if signInErr != nil {
			store.LogSystem("error", "115", fmt.Sprintf("自动签到 cron 注册失败: %v", signInErr))
		} else {
			logger.Infof("已注册自动签到定时任务: %s (entryID: %d)", signInCronExpr, signInEntryID)
			rememberScheduledTask(signInEntryID, "115 自动签到")
		}
	}

	registerEmbyShadowSyncScheduler()
	registerDownloadCompleteOrganizerScheduler()
	registerPendingDeletionScheduler()
}

func registerPendingDeletionScheduler() {
	if _, err := cronScheduler.AddFunc("0 15 * * * *", func() {
		cfg, cfgErr := gcfg.Load(configPath)
		if cfgErr != nil || !cfg.Emby.DelayedDeleteEnabled {
			return
		}
		_, _ = runDuePendingDeletions(context.Background(), cfg, true)
	}); err != nil {
		store.LogSystem("error", "emby", fmt.Sprintf("延迟回收定时清理任务注册失败: %v", err))
	}
}

func registerEmbyShadowSyncScheduler() {
	if cfg, err := gcfg.Load(configPath); err == nil && strings.TrimSpace(cfg.Emby.URL) != "" && strings.TrimSpace(cfg.Emby.APIKey) != "" {
		id, err := cronScheduler.AddFunc("0 */30 * * * *", func() {
			go runEmbyShadowSync("定时", false)
		})
		if err != nil {
			store.LogSystem("error", "emby", fmt.Sprintf("Emby 影子库定时任务注册失败: %v", err))
		} else {
			logger.Infof("已注册 Emby 影子库同步任务: */30 分钟 (entryID: %d)", id)
			rememberScheduledTask(id, "Emby 影子库同步")
		}
	}
}
