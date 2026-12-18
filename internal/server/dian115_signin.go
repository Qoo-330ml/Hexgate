package server

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const (
	dian115AutoSigninCronExpr = "0 5 8 * * *"
	dian115AutoSigninTaskName = "颠影自动签到"
)

var dian115AutoSigninMu sync.Mutex

type dian115CheckinExecutor func(ctx context.Context, inst gcfg.PluginInstance, sysProxy string, params map[string]any) (*vfsplugin.ActionResponse, error)

func shanghaiLocation() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

func isDian115AutoSigninEnabled(inst gcfg.PluginInstance) bool {
	if !inst.Enabled {
		return false
	}
	if gcfg.NormalizePluginStorageType(inst.Type) != "dian115" {
		return false
	}
	return pluginExtraBool(inst.Extra, "auto_signin")
}

func pluginExtraBool(extra map[string]any, key string) bool {
	if len(extra) == 0 {
		return false
	}
	v, ok := extra[key]
	if !ok || v == nil {
		return false
	}
	switch b := v.(type) {
	case bool:
		return b
	case string:
		switch strings.ToLower(strings.TrimSpace(b)) {
		case "true", "1", "yes", "on":
			return true
		default:
			return false
		}
	case int:
		return b != 0
	case int64:
		return b != 0
	case float64:
		return b != 0
	default:
		return false
	}
}

func pluginExtraString(extra map[string]any, key string) string {
	if len(extra) == 0 {
		return ""
	}
	v, ok := extra[key]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func collectDian115AutoSigninInstances(cfg *gcfg.Config) []gcfg.PluginInstance {
	if cfg == nil || len(cfg.Plugins.Instances) == 0 {
		return nil
	}
	out := make([]gcfg.PluginInstance, 0, len(cfg.Plugins.Instances))
	for _, inst := range cfg.Plugins.Instances {
		if isDian115AutoSigninEnabled(inst) {
			out = append(out, inst)
		}
	}
	return out
}

func shouldRunDian115StartupCatchupAt(now time.Time) bool {
	return now.In(shanghaiLocation()).Hour() >= 8
}

func registerDian115AutoSigninScheduler(cfg *gcfg.Config) {
	if cfg == nil || cronScheduler == nil {
		return
	}
	targets := collectDian115AutoSigninInstances(cfg)
	if len(targets) == 0 {
		return
	}
	entryID, err := cronScheduler.AddFunc(dian115AutoSigninCronExpr, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		runDian115AutoSignin(ctx, "定时自动签到", true)
	})
	if err != nil {
		hexlog.New("error", "subscription", "cron.register_failed").
			Narrative("注册颠影自动签到定时任务失败").
			Group("调度", hexlog.Mono("Cron", dian115AutoSigninCronExpr)).
			Error(err).
			Emit(store)
		return
	}
	if logger != nil {
		logger.Infof("已注册颠影自动签到定时任务，计划 %s（%d 个实例，调度 #%d）", dian115AutoSigninCronExpr, len(targets), entryID)
	}
	rememberScheduledTask(entryID, dian115AutoSigninTaskName)
}

func maybeRunDian115StartupCatchup(ctx context.Context) {
	if !shouldRunDian115StartupCatchupAt(time.Now()) {
		return
	}
	runDian115AutoSignin(ctx, "启动补签", true)
}

func runDian115AutoSignin(ctx context.Context, trigger string, skipIfDoneToday bool) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		hexlog.New("error", "subscription", "dian115.signin_config_failed").
			Narrative("执行颠影自动签到时加载配置失败").
			Group("任务", hexlog.F("触发方式", trigger)).
			Error(err).
			Emit(store)
		return
	}
	runDian115AutoSigninWithExecutor(ctx, cfg, trigger, skipIfDoneToday, executeDian115CheckinViaPlugin)
}

func runDian115AutoSigninWithExecutor(
	ctx context.Context,
	cfg *gcfg.Config,
	trigger string,
	skipIfDoneToday bool,
	execFn dian115CheckinExecutor,
) {
	dian115AutoSigninMu.Lock()
	defer dian115AutoSigninMu.Unlock()

	targets := collectDian115AutoSigninInstances(cfg)
	if len(targets) == 0 {
		return
	}
	if execFn == nil {
		execFn = executeDian115CheckinViaPlugin
	}
	sysProxy := ""
	if cfg != nil {
		sysProxy = cfg.System.Proxy
	}
	for _, inst := range targets {
		instLabel := strings.TrimSpace(inst.Name)
		if instLabel == "" {
			instLabel = strings.TrimSpace(inst.ID)
		}
		mode := strings.ToLower(pluginExtraString(inst.Extra, "signin_mode"))
		if mode != "lucky" {
			mode = "normal"
		}
		params := map[string]any{
			"mode":               mode,
			"skip_if_done_today": skipIfDoneToday,
		}
		instCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
		resp, err := execFn(instCtx, inst, sysProxy, params)
		cancel()
		emitDian115SigninLog(instLabel, mode, trigger, resp, err)
	}
}

func executeDian115CheckinViaPlugin(ctx context.Context, inst gcfg.PluginInstance, sysProxy string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	rpcCfg := toPluginRPCConfigWithSystem(inst, sysProxy)
	client, err := pluginhost.Default().EnsureClient(ctx, "dian115")
	if err != nil {
		return nil, fmt.Errorf("连接颠影插件失败: %w", err)
	}
	if err := client.UpsertInstance(ctx, rpcCfg); err != nil {
		return nil, fmt.Errorf("初始化颠影实例失败: %w", err)
	}
	return client.ExecuteAction(ctx, rpcCfg.ID, "checkin", params)
}

func emitDian115SigninLog(instLabel, mode, trigger string, resp *vfsplugin.ActionResponse, err error) {
	if strings.TrimSpace(instLabel) == "" {
		instLabel = "颠影"
	}
	if strings.TrimSpace(trigger) == "" {
		trigger = "自动签到"
	}
	modeLabel := "普通签到"
	if strings.EqualFold(strings.TrimSpace(mode), "lucky") {
		modeLabel = "幸运签到"
	}

	if err != nil {
		hexlog.New("warn", "subscription", "dian115.signin_failed").
			Narrative("颠影「%s」%s失败：%v", instLabel, trigger, err).
			Group("颠影签到",
				hexlog.F("实例", instLabel),
				hexlog.F("方式", trigger),
				hexlog.F("模式", modeLabel),
			).
			Error(err).
			Emit(store)
		return
	}
	if resp == nil || !resp.OK {
		msg := "未知错误"
		if resp != nil && strings.TrimSpace(resp.Message) != "" {
			msg = strings.TrimSpace(resp.Message)
		}
		hexlog.New("warn", "subscription", "dian115.signin_failed").
			Narrative("颠影「%s」%s未成功：%s", instLabel, trigger, msg).
			Group("颠影签到",
				hexlog.F("实例", instLabel),
				hexlog.F("方式", trigger),
				hexlog.F("模式", modeLabel),
				hexlog.F("回执", msg),
			).
			Emit(store)
		return
	}

	alreadySigned := actionDataBool(resp.Data, "already_signed")
	skippedLocal := actionDataBool(resp.Data, "skipped_local")
	pointsDelta := actionDataInt(resp.Data, "points_delta")
	pointsBalance := actionDataInt(resp.Data, "points_balance")
	streak := actionDataInt(resp.Data, "consecutive_signin")
	msg := strings.TrimSpace(resp.Message)
	if msg == "" {
		if alreadySigned {
			msg = "今日已签到"
		} else {
			msg = "签到成功"
		}
	}

	if alreadySigned {
		// 重启后的启动补签如果命中本地今日已签记录，仅写运行日志，避免每次重启刷屏系统日志。
		if skippedLocal && trigger == "启动补签" {
			if logger != nil {
				logger.Infof("颠影「%s」今日已签到（本地已记录），跳过启动补签", instLabel)
			}
			return
		}
		hexlog.New("info", "subscription", "dian115.signin_already").
			Narrative("颠影「%s」今日已签到：%s", instLabel, msg).
			Group("颠影签到",
				hexlog.F("实例", instLabel),
				hexlog.F("方式", trigger),
				hexlog.F("模式", modeLabel),
				hexlog.F("回执", msg),
			).
			Emit(store)
		return
	}

	fields := []hexlog.Fact{
		hexlog.F("实例", instLabel),
		hexlog.F("方式", trigger),
		hexlog.F("模式", modeLabel),
		hexlog.F("回执", msg),
	}
	if pointsDelta > 0 {
		fields = append(fields, hexlog.F("获得积分", fmt.Sprintf("+%d", pointsDelta)))
	}
	if pointsBalance > 0 {
		fields = append(fields, hexlog.F("当前积分", strconv.Itoa(pointsBalance)))
	}
	if streak > 0 {
		fields = append(fields, hexlog.F("连续签到", fmt.Sprintf("%d 天", streak)))
	}
	hexlog.New("success", "subscription", "dian115.signin_ok").
		Narrative("颠影「%s」%s成功：%s", instLabel, trigger, msg).
		Group("颠影签到", fields...).
		Data("points_delta", pointsDelta).
		Data("points_balance", pointsBalance).
		Data("consecutive_signin", streak).
		Emit(store)
}

func actionDataBool(data map[string]any, key string) bool {
	return pluginExtraBool(data, key)
}

func actionDataInt(data map[string]any, key string) int {
	if len(data) == 0 {
		return 0
	}
	v, ok := data[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		if parsed, err := strconv.Atoi(strings.TrimSpace(fmt.Sprint(v))); err == nil {
			return parsed
		}
		return 0
	}
}
