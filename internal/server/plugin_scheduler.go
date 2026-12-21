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

type pluginScheduledActionExecutor func(
	ctx context.Context,
	pluginID string,
	inst gcfg.PluginInstance,
	actionID string,
	sysProxy string,
	params map[string]any,
) (*vfsplugin.ActionResponse, error)

type pluginScheduledTaskSpec struct {
	PluginID    string
	DisplayName string
	Spec        vfsplugin.ScheduledActionSpec
}

var (
	pluginScheduledMuMap sync.Map // key: "<pluginID>:<specID>" -> *sync.Mutex
)

func getPluginScheduledMutex(pluginID, specID string) *sync.Mutex {
	key := strings.ToLower(strings.TrimSpace(pluginID)) + ":" + strings.ToLower(strings.TrimSpace(specID))
	val, _ := pluginScheduledMuMap.LoadOrStore(key, &sync.Mutex{})
	return val.(*sync.Mutex)
}

func shanghaiLocation() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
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

func collectPluginScheduledSpecs(ctx context.Context) []pluginScheduledTaskSpec {
	descriptors := pluginhost.Default().DiscoverPlugins(ctx)
	var out []pluginScheduledTaskSpec
	for _, d := range descriptors {
		pid := pluginhost.NormalizePluginType(d.ID)
		if pid == "" || len(d.Manifest.ScheduledActions) == 0 {
			continue
		}
		display := strings.TrimSpace(d.Manifest.DisplayName)
		if display == "" {
			display = pid
		}
		for _, spec := range d.Manifest.ScheduledActions {
			if strings.TrimSpace(spec.ActionID) == "" || strings.TrimSpace(spec.DefaultCron) == "" {
				continue
			}
			out = append(out, pluginScheduledTaskSpec{
				PluginID:    pid,
				DisplayName: display,
				Spec:        spec,
			})
		}
	}
	return out
}

func isPluginScheduledActionEnabled(inst gcfg.PluginInstance, pluginID string, spec vfsplugin.ScheduledActionSpec) bool {
	if !inst.Enabled {
		return false
	}
	if gcfg.NormalizePluginStorageType(inst.Type) != pluginhost.NormalizePluginType(pluginID) {
		return false
	}
	if key := strings.TrimSpace(spec.EnableExtraKey); key != "" {
		return pluginExtraBool(inst.Extra, key)
	}
	return true
}

func collectPluginScheduledInstances(cfg *gcfg.Config, pluginID string, spec vfsplugin.ScheduledActionSpec) []gcfg.PluginInstance {
	if cfg == nil || len(cfg.Plugins.Instances) == 0 {
		return nil
	}
	out := make([]gcfg.PluginInstance, 0, len(cfg.Plugins.Instances))
	for _, inst := range cfg.Plugins.Instances {
		if isPluginScheduledActionEnabled(inst, pluginID, spec) {
			out = append(out, inst)
		}
	}
	return out
}

func shouldRunScheduledCatchupAt(now time.Time, catchupAfterHour int) bool {
	if catchupAfterHour < 0 || catchupAfterHour > 23 {
		return false
	}
	return now.In(shanghaiLocation()).Hour() >= catchupAfterHour
}

func registerPluginScheduledActions(cfg *gcfg.Config) {
	if cfg == nil || cronScheduler == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	specs := collectPluginScheduledSpecs(ctx)
	for _, item := range specs {
		targets := collectPluginScheduledInstances(cfg, item.PluginID, item.Spec)
		if len(targets) == 0 {
			continue
		}
		taskSpec := item
		title := strings.TrimSpace(taskSpec.Spec.Title)
		if title == "" {
			title = "定时任务"
		}
		cronExpr := strings.TrimSpace(taskSpec.Spec.DefaultCron)
		taskName := fmt.Sprintf("%s %s", taskSpec.DisplayName, title)
		entryID, err := cronScheduler.AddFunc(cronExpr, func() {
			runCtx, runCancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer runCancel()
			runPluginScheduledAction(runCtx, taskSpec.PluginID, taskSpec.DisplayName, taskSpec.Spec, "定时"+title, true)
		})
		if err != nil {
			hexlog.New("error", "subscription", "cron.register_failed").
				Narrative("注册插件定时任务「%s」失败", taskName).
				Group("调度", hexlog.F("插件", taskSpec.DisplayName), hexlog.Mono("Cron", cronExpr)).
				Error(err).
				Emit(store)
			continue
		}
		if logger != nil {
			logger.Infof("已注册插件定时任务「%s」，计划 %s（%d 个实例，调度 #%d）", taskName, cronExpr, len(targets), entryID)
		}
		rememberScheduledTask(entryID, taskName)
	}
}

func maybeRunPluginScheduledStartupCatchup(ctx context.Context) {
	specs := collectPluginScheduledSpecs(ctx)
	now := time.Now()
	for _, item := range specs {
		if item.Spec.CatchupAfterHour == nil {
			continue
		}
		if !shouldRunScheduledCatchupAt(now, *item.Spec.CatchupAfterHour) {
			continue
		}
		runPluginScheduledAction(ctx, item.PluginID, item.DisplayName, item.Spec, "启动补签", true)
	}
}

func runPluginScheduledAction(
	ctx context.Context,
	pluginID, displayName string,
	spec vfsplugin.ScheduledActionSpec,
	trigger string,
	skipIfDoneToday bool,
) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		hexlog.New("error", "subscription", "plugin.scheduled_config_failed").
			Narrative("执行插件「%s」定时动作时加载配置失败", displayName).
			Group("任务", hexlog.F("插件", displayName), hexlog.F("触发方式", trigger)).
			Error(err).
			Emit(store)
		return
	}
	runPluginScheduledActionWithExecutor(ctx, cfg, pluginID, displayName, spec, trigger, skipIfDoneToday, executePluginScheduledActionViaRPC)
}

func runPluginScheduledActionWithExecutor(
	ctx context.Context,
	cfg *gcfg.Config,
	pluginID, displayName string,
	spec vfsplugin.ScheduledActionSpec,
	trigger string,
	skipIfDoneToday bool,
	execFn pluginScheduledActionExecutor,
) {
	mu := getPluginScheduledMutex(pluginID, spec.ID)
	mu.Lock()
	defer mu.Unlock()

	targets := collectPluginScheduledInstances(cfg, pluginID, spec)
	if len(targets) == 0 {
		return
	}
	if execFn == nil {
		execFn = executePluginScheduledActionViaRPC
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
		mode := ""
		params := map[string]any{
			"skip_if_done_today": skipIfDoneToday,
		}
		if modeKey := strings.TrimSpace(spec.ModeExtraKey); modeKey != "" {
			mode = strings.ToLower(pluginExtraString(inst.Extra, modeKey))
			if mode == "" {
				mode = "normal"
			}
			params["mode"] = mode
		}
		instCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
		resp, err := execFn(instCtx, pluginID, inst, spec.ActionID, sysProxy, params)
		cancel()
		emitPluginScheduledActionLog(pluginID, displayName, instLabel, mode, trigger, resp, err)
	}
}

func executePluginScheduledActionViaRPC(
	ctx context.Context,
	pluginID string,
	inst gcfg.PluginInstance,
	actionID string,
	sysProxy string,
	params map[string]any,
) (*vfsplugin.ActionResponse, error) {
	rpcCfg := toPluginRPCConfigWithSystem(inst, sysProxy)
	client, err := pluginhost.Default().EnsureClient(ctx, pluginID)
	if err != nil {
		return nil, fmt.Errorf("连接插件 %s 失败: %w", pluginID, err)
	}
	if err := client.UpsertInstance(ctx, rpcCfg); err != nil {
		return nil, fmt.Errorf("初始化插件实例 %s 失败: %w", rpcCfg.ID, err)
	}
	return client.ExecuteAction(ctx, rpcCfg.ID, actionID, params)
}

func isPluginCheckinAction(ctx context.Context, pluginID, actionID string) (bool, string, string) {
	normAction := strings.ToLower(strings.TrimSpace(actionID))
	displayName := pluginID
	modeKey := "signin_mode"
	if mf, err := pluginhost.Default().LookupPluginManifest(ctx, pluginID); err == nil && mf != nil {
		if strings.TrimSpace(mf.DisplayName) != "" {
			displayName = strings.TrimSpace(mf.DisplayName)
		}
		for _, sa := range mf.ScheduledActions {
			if strings.EqualFold(strings.TrimSpace(sa.ActionID), normAction) {
				if strings.TrimSpace(sa.ModeExtraKey) != "" {
					modeKey = strings.TrimSpace(sa.ModeExtraKey)
				}
				return true, displayName, modeKey
			}
		}
	}
	if normAction == "checkin" || normAction == "signin" {
		return true, displayName, modeKey
	}
	return false, displayName, modeKey
}

func emitPluginScheduledActionLog(pluginID, displayName, instLabel, mode, trigger string, resp *vfsplugin.ActionResponse, err error) {
	if store == nil {
		return
	}
	normID := pluginhost.NormalizePluginType(pluginID)
	if normID == "" {
		normID = "plugin"
	}
	if strings.TrimSpace(displayName) == "" {
		displayName = normID
	}
	if strings.TrimSpace(instLabel) == "" {
		instLabel = displayName
	}
	if strings.TrimSpace(trigger) == "" {
		trigger = "自动签到"
	}

	modeLabel := ""
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "normal":
		modeLabel = "普通模式"
	case "lucky":
		modeLabel = "幸运模式"
	default:
		modeLabel = strings.TrimSpace(mode)
	}

	groupName := displayName + "签到"
	baseFields := func() []hexlog.Fact {
		fields := []hexlog.Fact{
			hexlog.F("插件", displayName),
			hexlog.F("实例", instLabel),
			hexlog.F("方式", trigger),
		}
		if modeLabel != "" {
			fields = append(fields, hexlog.F("模式", modeLabel))
		}
		return fields
	}

	if err != nil {
		hexlog.New("warn", "subscription", normID+".signin_failed").
			Narrative("%s「%s」%s失败：%v", displayName, instLabel, trigger, err).
			Group(groupName, baseFields()...).
			Error(err).
			Emit(store)
		return
	}
	if resp == nil || !resp.OK {
		msg := "未知错误"
		if resp != nil && strings.TrimSpace(resp.Message) != "" {
			msg = strings.TrimSpace(resp.Message)
		}
		fields := append(baseFields(), hexlog.F("回执", msg))
		hexlog.New("warn", "subscription", normID+".signin_failed").
			Narrative("%s「%s」%s未成功：%s", displayName, instLabel, trigger, msg).
			Group(groupName, fields...).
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
		if skippedLocal && trigger == "启动补签" {
			if logger != nil {
				logger.Infof("%s「%s」今日已签到（本地已记录），跳过启动补签", displayName, instLabel)
			}
			return
		}
		fields := append(baseFields(), hexlog.F("回执", msg))
		hexlog.New("info", "subscription", normID+".signin_already").
			Narrative("%s「%s」今日已签到：%s", displayName, instLabel, msg).
			Group(groupName, fields...).
			Emit(store)
		return
	}

	fields := append(baseFields(), hexlog.F("回执", msg))
	if pointsDelta > 0 {
		fields = append(fields, hexlog.F("获得积分", fmt.Sprintf("+%d", pointsDelta)))
	}
	if pointsBalance > 0 {
		fields = append(fields, hexlog.F("当前积分", strconv.Itoa(pointsBalance)))
	}
	if streak > 0 {
		fields = append(fields, hexlog.F("连续签到", fmt.Sprintf("%d 天", streak)))
	}
	hexlog.New("success", "subscription", normID+".signin_ok").
		Narrative("%s「%s」%s成功：%s", displayName, instLabel, trigger, msg).
		Group(groupName, fields...).
		Data("points_delta", pointsDelta).
		Data("points_balance", pointsBalance).
		Data("consecutive_signin", streak).
		Emit(store)
}
