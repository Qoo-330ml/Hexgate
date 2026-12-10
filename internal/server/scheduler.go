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
		taskName := task.Name
		taskLabel := formatLogTaskLabel(taskIndex, taskName)
		cronExpr := task.CronExpr

		if len(strings.Fields(cronExpr)) == 5 {
			cronExpr = "0 " + cronExpr
		}

		id, err := cronScheduler.AddFunc(cronExpr, func() {
			cronCfg, cronErr := gcfg.Load(configPath)
			if cronErr != nil {
				store.LogSystem("error", "strm", fmt.Sprintf("定时 STRM 任务加载配置失败 | 任务=%s | 错误=%v", taskLabel, cronErr))
				return
			}
			if missing := cronCfg.CheckStrmReady(); len(missing) > 0 {
				store.LogSystem("warn", "strm", fmt.Sprintf("跳过定时 STRM 任务 | 任务=%s | 原因=系统设置未完成：%s", taskLabel, strings.Join(missing, "；")))
				return
			}

			strmMu.Lock()
			if strmRunning {
				strmMu.Unlock()
				store.LogSystem("warn", "strm", fmt.Sprintf("跳过定时 STRM 任务 | 任务=%s | 原因=已有 STRM 生成任务正在运行", taskLabel))
				return
			}
			ctx, cancel := context.WithCancel(context.Background())
			strmRunning = true
			strmTaskIdx = taskIndex
			strmCancel = cancel
			strmMu.Unlock()

			store.LogSystem("info", "strm", fmt.Sprintf("定时触发 STRM 任务 | 任务=%s | 计划=%s", taskLabel, cronExpr))
			go runScheduledStrmGeneration(ctx, taskIndex)
		})

		if err != nil {
			store.LogSystem("error", "strm", fmt.Sprintf("注册定时 STRM 任务失败 | 任务=%s | 计划=%s | 错误=%v", taskLabel, task.CronExpr, err))
			continue
		}

		logger.Infof("已注册 STRM 定时任务 | 任务=%s | 计划=%s | 调度ID=%d", taskLabel, cronExpr, id)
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
		taskLabel := formatLogTaskLabel(taskIndex, task.Name)
		cronExpr := task.CronExpr
		if len(strings.Fields(cronExpr)) == 5 {
			cronExpr = "0 " + cronExpr
		}

		id, err := cronScheduler.AddFunc(cronExpr, func() {
			if orgService == nil {
				store.LogSystem("error", "organizer", fmt.Sprintf("跳过定时识别整理任务 | 任务=%s | 原因=识别整理服务未初始化", taskLabel))
				return
			}
			store.LogSystem("info", "organizer", fmt.Sprintf("定时触发识别整理任务 | 任务=%s | 计划=%s", taskLabel, cronExpr))
			if err := orgService.RunTaskAsync(taskIndex); err != nil {
				store.LogSystem("warn", "organizer", fmt.Sprintf("跳过定时识别整理任务 | 任务=%s | 原因=%v", taskLabel, err))
			}
		})
		if err != nil {
			store.LogSystem("error", "organizer", fmt.Sprintf("注册定时识别整理任务失败 | 任务=%s | 计划=%s | 错误=%v", taskLabel, task.CronExpr, err))
			continue
		}
		logger.Infof("已注册识别整理定时任务 | 任务=%s | 计划=%s | 调度ID=%d", taskLabel, cronExpr, id)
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
				store.LogSystem("error", "115", fmt.Sprintf("115 自动签到加载配置失败 | 错误=%v", signInCfgErr))
				return
			}
			if !signInCfg.Cookies.SignInEnabled {
				return
			}
			activeCookies := signInCfg.ActiveAllCookies()
			activeCookies = unique115SignInCookiesByUserID(activeCookies)
			if len(activeCookies) == 0 {
				store.LogSystem("warn", "115", "跳过 115 自动签到 | 原因=没有可用的 Cookie 账号")
				return
			}
			for _, cookieEntry := range activeCookies {
				d, err := dualdriver.NewCookie115DualDriver(cookieEntry.Name, cookieEntry.Cookie, signInCfg.Cookies.QPS, "")
				if err != nil {
					store.LogSystem("warn", "115", fmt.Sprintf("115 自动签到失败 | 账号=%s | 阶段=初始化驱动 | 错误=%v", cookieEntry.Name, err))
					continue
				}
				result, err := d.SignIn(context.Background())
				if err != nil {
					store.LogSystem("warn", "115", fmt.Sprintf("115 自动签到失败 | 账号=%s | 阶段=请求签到接口 | 错误=%v", cookieEntry.Name, err))
					continue
				}
				if !result.Success {
					store.LogSystem("warn", "115", fmt.Sprintf("115 自动签到失败 | 账号=%s | 原因=%s", cookieEntry.Name, result.Msg))
					continue
				}
				store.LogSystem("success", "115", fmt.Sprintf("115 自动签到成功 | 账号=%s | 结果=%s", cookieEntry.Name, result.Msg))
			}
		})
		if signInErr != nil {
			store.LogSystem("error", "115", fmt.Sprintf("注册 115 自动签到定时任务失败 | 计划=%s | 错误=%v", signInCronExpr, signInErr))
		} else {
			logger.Infof("已注册 115 自动签到定时任务 | 计划=%s | 调度ID=%d", signInCronExpr, signInEntryID)
			rememberScheduledTask(signInEntryID, "115 自动签到")
		}
	}

	registerEmbyShadowSyncScheduler()
	registerDownloadCompleteOrganizerScheduler()
	registerPendingDeletionScheduler()
	registerPTCookieSyncScheduler(cfg)
}

func registerPendingDeletionScheduler() {
	if _, err := cronScheduler.AddFunc("0 15 * * * *", func() {
		cfg, cfgErr := gcfg.Load(configPath)
		if cfgErr != nil || !cfg.Emby.DelayedDeleteEnabled {
			return
		}
		_, _ = runDuePendingDeletions(context.Background(), cfg, true)
	}); err != nil {
		store.LogSystem("error", "emby", fmt.Sprintf("注册延迟回收定时清理任务失败 | 错误=%v", err))
	}
}

func registerEmbyShadowSyncScheduler() {
	if cfg, err := gcfg.Load(configPath); err == nil && strings.TrimSpace(cfg.Emby.URL) != "" && strings.TrimSpace(cfg.Emby.APIKey) != "" {
		id, err := cronScheduler.AddFunc("0 */30 * * * *", func() {
			go runEmbyShadowSync("定时", false)
		})
		if err != nil {
			store.LogSystem("error", "emby", fmt.Sprintf("注册 Emby 影子库定时同步任务失败 | 错误=%v", err))
		} else {
			logger.Infof("已注册 Emby 影子库定时同步任务 | 计划=每 30 分钟 | 调度ID=%d", id)
			rememberScheduledTask(id, "Emby 影子库同步")
		}
	}
}
