package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/notification"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/strm"
	"github.com/Qoo-330ml/Hexgate/internal/subscription"
)

func recoverMediaPipelineJobs() {
	if store == nil {
		return
	}
	if err := store.MarkInterruptedMediaPipelineTransfersNeedsReview(); err != nil {
		hexlog.New("warn", "organizer", "pipeline.recover_mark_failed").
			Narrative("启动恢复时未能标记上次中断的媒体流水线状态").
			Error(err).
			Emit(store)
	} else if jobs, _, lErr := store.ListMediaPipelineJobs(database.MediaPipelineStatusNeedsReview, 0, 20, 0); lErr == nil {
		for _, j := range jobs {
			if j.ErrorCode == "TRANSFER_INTERRUPTED" {
				hexlog.New("error", "organizer", "pipeline.transfer_interrupted").
					Narrative("%s转存中途因服务重启中断，需人工确认或重试", pipelineJobDisplaySubject(&j, j.ID)).
					Group("诊断", hexlog.Mono("任务编号", fmt.Sprintf("#%d", j.ID)), hexlog.Mono("原因码", j.ErrorCode)).
					Emit(store)
			}
		}
	}
	jobs, err := store.ListRecoverableMediaPipelineJobs()
	if err != nil {
		hexlog.New("warn", "organizer", "pipeline.recover_load_failed").
			Narrative("启动恢复时加载未完成媒体流水线失败").
			Error(err).
			Emit(store)
		return
	}
	for _, job := range jobs {
		enqueuePostShareTransferFlow(postShareTransferJob{
			PipelineJobID: job.ID,
			TaskIndex:     job.OrganizerTaskIndex,
			SnapshotID:    job.SnapshotID,
		})
	}
	if len(jobs) > 0 {
		hexlog.New("info", "organizer", "pipeline.recovered").
			Narrative("服务启动时已自动接续 %d 条上次未完成的媒体流水线", len(jobs)).
			Metric("恢复数量", fmt.Sprintf("%d 条", len(jobs))).
			Emit(store)
	}
}

func buildMediaPipelineJob(req shareTransferRequest, taskIndex int, strmTasks []int, autoOrganize, autoGenerateSTRM bool) (*database.MediaPipelineJob, error) {
	mediaType := strings.ToLower(strings.TrimSpace(req.MediaType))
	if len(req.CorrelationID) > 64 || len(req.CanonicalTitle) > 512 || len(req.OriginalTitle) > 512 {
		return nil, fmt.Errorf("媒体流水线身份字段过长")
	}
	if req.StartEpisodeNumber < 0 || req.TotalEpisodeCount < 0 || (req.SeasonNumber != nil && *req.SeasonNumber < 0) {
		return nil, fmt.Errorf("媒体流水线季集范围不能为负数")
	}
	hasTMDBID := req.TMDBID > 0
	hasMediaType := mediaType != ""
	if hasTMDBID != hasMediaType {
		return nil, fmt.Errorf("媒体流水线身份必须同时包含 tmdb_id 和 media_type")
	}
	if hasMediaType && mediaType != "movie" && mediaType != "tv" {
		return nil, fmt.Errorf("不支持的媒体类型: %s", mediaType)
	}
	if mediaType == "movie" && (req.SeasonNumber != nil || req.StartEpisodeNumber > 0 || req.TotalEpisodeCount > 0) {
		return nil, fmt.Errorf("电影媒体身份不能包含剧集范围")
	}
	identityMode := "infer"
	if hasTMDBID {
		identityMode = "locked"
	}
	origin := strings.ToLower(strings.TrimSpace(req.Origin))
	if origin == "" {
		origin = "external_api"
	}
	strmJSON, err := json.Marshal(strmTasks)
	if err != nil {
		return nil, err
	}
	correlationID := strings.TrimSpace(req.CorrelationID)
	if correlationID == "" {
		correlationID = newMediaPipelineCorrelationID()
	}
	return &database.MediaPipelineJob{
		CorrelationID:       correlationID,
		IdentityMode:        identityMode,
		Origin:              origin,
		SubscriptionID:      req.SubscriptionID,
		MediaRequestID:      req.MediaRequestID,
		MediaType:           mediaType,
		TMDBID:              req.TMDBID,
		CanonicalTitle:      strings.TrimSpace(req.CanonicalTitle),
		OriginalTitle:       strings.TrimSpace(req.OriginalTitle),
		MediaYear:           req.Year,
		SeasonNumber:        req.SeasonNumber,
		StartEpisodeNumber:  req.StartEpisodeNumber,
		TotalEpisodeCount:   req.TotalEpisodeCount,
		OrganizerTaskIndex:  taskIndex,
		STRMTaskIndexesJSON: string(strmJSON),
		AutoOrganize:        autoOrganize,
		AutoGenerateSTRM:    autoGenerateSTRM,
		OverwriteExisting:   req.OverwriteExisting,
		Stage:               database.MediaPipelineStageTransfer,
		Status:              database.MediaPipelineStatusRunning,
	}, nil
}

func newMediaPipelineCorrelationID() string {
	var value [16]byte
	if _, err := rand.Read(value[:]); err == nil {
		return hex.EncodeToString(value[:])
	}
	return fmt.Sprintf("pipeline-%d", time.Now().UnixNano())
}

func markMediaPipelineTransferred(jobID, snapshotID uint, autoOrganize, autoGenerateSTRM bool) error {
	stage := database.MediaPipelineStageCompleted
	status := database.MediaPipelineStatusSucceeded
	if autoOrganize && snapshotID > 0 {
		stage = database.MediaPipelineStageOrganize
		status = database.MediaPipelineStatusPending
	} else if autoGenerateSTRM {
		stage = database.MediaPipelineStageSTRM
		status = database.MediaPipelineStatusPending
	}
	values := map[string]any{
		"snapshot_id":   snapshotID,
		"stage":         stage,
		"status":        status,
		"error_code":    "",
		"error_message": "",
	}
	if snapshotID == 0 && autoOrganize {
		values["status"] = database.MediaPipelineStatusNeedsReview
		values["error_code"] = "SNAPSHOT_MISSING"
		values["error_message"] = "转存完成但未能记录资源快照，已阻止自动整理"
	}
	if err := store.UpdateMediaPipelineJob(jobID, values); err != nil {
		return fmt.Errorf("更新媒体流水线任务失败: %w", err)
	}
	if snapshotID == 0 && autoOrganize {
		hexlog.New("error", "organizer", "pipeline.needs_review").
			Narrative("媒体流水线 #%d 转存完成但未能记录资源快照，已转入人工审核", jobID).
			Group("流水线", hexlog.Mono("流水线 ID", fmt.Sprintf("#%d", jobID)), hexlog.Mono("错误码", "SNAPSHOT_MISSING")).
			Emit(store)
		triggerSubscriptionSyncForPipeline(jobID)
	} else if status == database.MediaPipelineStatusSucceeded {
		triggerSubscriptionSyncForPipeline(jobID)
	}
	return nil
}

func runPostShareTransferJob(job postShareTransferJob) {
	if job.PipelineJobID == 0 {
		runPostShareTransferFlow(0, job.TaskIndex, job.Task, job.StrmTasks, job.AutoOrganize, job.AutoOrganize, job.AutoGenerateStrm, job.TMDBID, job.MediaType, job.SeasonNumber, job.SnapshotID)
		return
	}
	pipeline, err := store.GetMediaPipelineJob(job.PipelineJobID)
	if err != nil {
		hexlog.New("error", "organizer", "pipeline.load_failed").
			Narrative("加载媒体流水线 #%d 失败", job.PipelineJobID).
			Group("流水线", hexlog.Mono("流水线 ID", fmt.Sprintf("#%d", job.PipelineJobID))).
			Error(err).
			Emit(store)
		return
	}
	if pipeline.Status != database.MediaPipelineStatusPending && pipeline.Status != database.MediaPipelineStatusRunning {
		return
	}
	if advanceCompletedOrganizerPipeline(pipeline) {
		return
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil || pipeline.OrganizerTaskIndex < 0 || pipeline.OrganizerTaskIndex >= len(cfg.Organizer.Tasks) {
		if err == nil {
			err = fmt.Errorf("无效的识别整理任务索引: %d", pipeline.OrganizerTaskIndex)
		}
		markMediaPipelineFailed(pipeline.ID, database.MediaPipelineStageOrganize, "PIPELINE_CONFIG_INVALID", err, false)
		return
	}
	var strmTasks []int
	if raw := strings.TrimSpace(pipeline.STRMTaskIndexesJSON); raw != "" {
		if err := json.Unmarshal([]byte(raw), &strmTasks); err != nil {
			markMediaPipelineFailed(pipeline.ID, pipeline.Stage, "PIPELINE_CONTEXT_INVALID", err, true)
			return
		}
	}
	task := cfg.Organizer.Tasks[pipeline.OrganizerTaskIndex]
	autoGenerateSTRM := pipeline.AutoGenerateSTRM || task.AutoGenerateStrm
	if autoGenerateSTRM && len(strmTasks) == 0 {
		strmTasks = matchingStrmTaskIndexes(cfg, task)
	}
	now := time.Now()
	if err := store.UpdateMediaPipelineJob(pipeline.ID, map[string]any{
		"status":          database.MediaPipelineStatusRunning,
		"attempts":        pipeline.Attempts + 1,
		"last_attempt_at": &now,
		"error_code":      "",
		"error_message":   "",
	}); err != nil {
		hexlog.New("error", "organizer", "pipeline.update_failed").
			Narrative("更新媒体流水线 #%d 运行状态失败", pipeline.ID).
			Group("流水线", hexlog.Mono("流水线 ID", fmt.Sprintf("#%d", pipeline.ID))).
			Error(err).
			Emit(store)
		return
	}
	runOrganizer := pipeline.AutoOrganize && pipeline.Stage == database.MediaPipelineStageOrganize
	runPostShareTransferFlow(
		pipeline.ID,
		pipeline.OrganizerTaskIndex,
		task,
		strmTasks,
		runOrganizer,
		pipeline.AutoOrganize,
		autoGenerateSTRM,
		pipeline.TMDBID,
		pipeline.MediaType,
		pipeline.SeasonNumber,
		pipeline.SnapshotID,
	)
}

// advanceCompletedOrganizerPipeline closes the restart window between organizer
// completion and the pipeline's transition to STRM.
func advanceCompletedOrganizerPipeline(pipeline *database.MediaPipelineJob) bool {
	if pipeline == nil || pipeline.Stage != database.MediaPipelineStageOrganize || pipeline.SnapshotID == 0 {
		return false
	}
	snapshot, err := store.GetShareTransferSnapshot(pipeline.SnapshotID)
	if err != nil || snapshot.PipelineJobID != pipeline.ID {
		if err == nil {
			err = fmt.Errorf("快照 %d 与媒体流水线任务 %d 绑定不一致", snapshot.ID, pipeline.ID)
		}
		markMediaPipelineFailed(pipeline.ID, database.MediaPipelineStageOrganize, "SNAPSHOT_IDENTITY_MISMATCH", err, true)
		return true
	}
	if snapshot.Status != "completed" {
		return false
	}
	if !pipeline.AutoGenerateSTRM {
		setMediaPipelineState(pipeline.ID, database.MediaPipelineStageCompleted, database.MediaPipelineStatusSucceeded)
		return true
	}
	pipeline.Stage = database.MediaPipelineStageSTRM
	setMediaPipelineState(pipeline.ID, database.MediaPipelineStageSTRM, database.MediaPipelineStatusPending)
	return false
}

func runPostShareTransferFlow(pipelineJobID uint, taskIndex int, task gcfg.OrganizerTask, strmTasks []int, runOrganizer, pipelineUsesOrganizer, autoGenerateStrm bool, tmdbID int, mediaType string, seasonNumber *int, snapshotID uint) {
	ctx := context.Background()
	var strmPaths []string
	var strmEntries []strm.MediaEntry
	if runOrganizer {
		effectiveSourcePath := task.SourcePath
		sourcePathOverride := ""
		if snapshotID > 0 && store != nil {
			if snap, sErr := store.GetShareTransferSnapshot(snapshotID); sErr == nil && snap != nil && strings.TrimSpace(snap.SavePath) != "" {
				if clean115Path(snap.SavePath) != clean115Path(task.SourcePath) {
					effectiveSourcePath = strings.TrimSpace(snap.SavePath)
					sourcePathOverride = effectiveSourcePath
				}
			}
		}
		taskDisplay := firstNonEmpty(task.Name, fmt.Sprintf("#%d", taskIndex))
		if logger != nil {
			logger.Infof("[organizer] 转存完成，开始整理「%s」（来源：%s，任务 #%d）", taskDisplay, firstNonEmpty(effectiveSourcePath, "-"), pipelineJobID)
		}
		hint := organizer.MediaHint{PipelineJobID: pipelineJobID, TMDBID: tmdbID, MediaType: mediaType, SeasonNumber: seasonNumber, SnapshotID: snapshotID, SourcePathOverride: sourcePathOverride}
		result, err := runQueuedOrganizerTask(ctx, taskIndex, &hint)
		if err != nil {
			var contextErr *organizer.MediaContextError
			if errors.As(err, &contextErr) {
				markMediaPipelineFailed(pipelineJobID, database.MediaPipelineStageOrganize, contextErr.Code, err, true)
			} else {
				markMediaPipelineFailed(pipelineJobID, database.MediaPipelineStageOrganize, "ORGANIZE_FAILED", err, false)
			}
			// 有 pipelineJobID 时 markMediaPipelineFailed 已输出带片名的易懂错误日志，避免重复双报。
			if pipelineJobID == 0 {
				hexlog.New("error", "organizer", "organizer.post_share_failed").
					Narrative("转存后整理「%s」失败", taskDisplay).
					Group("整理", hexlog.F("整理任务", taskDisplay)).
					Error(err).
					Data("error", err.Error()).
					Emit(store)
			}
			return
		}
		strmPaths = result.StrmPaths
		strmEntries = result.StrmEntries
		if autoGenerateStrm {
			setMediaPipelineState(pipelineJobID, database.MediaPipelineStageSTRM, database.MediaPipelineStatusRunning)
		} else {
			setMediaPipelineState(pipelineJobID, database.MediaPipelineStageCompleted, database.MediaPipelineStatusSucceeded)
		}
	}

	if !autoGenerateStrm {
		return
	}
	if len(strmTasks) == 0 {
		markMediaPipelineFailed(pipelineJobID, database.MediaPipelineStageSTRM, "STRM_TASK_MISSING", errors.New("未找到匹配的 STRM 任务"), false)
		hexlog.New("error", "strm", "pipeline.strm_missing").
			Narrative("分享转存后未匹配到对应的 STRM 任务，已标记流水线失败").
			Group("整理配置",
				hexlog.F("整理任务", formatLogTaskLabel(taskIndex, task.Name)),
				hexlog.Mono("电影目标", task.MovieDestPath),
				hexlog.Mono("剧集目标", task.TVDestPath),
			).
			Emit(store)
		return
	}
	if pipelineJobID != 0 && pipelineUsesOrganizer && len(strmEntries) == 0 && len(strmPaths) == 0 {
		recovered, err := strmEntriesForMediaPipeline(pipelineJobID, mediaType, tmdbID)
		if err != nil {
			markMediaPipelineFailed(pipelineJobID, database.MediaPipelineStageSTRM, "STRM_CONTEXT_LOAD_FAILED", err, false)
			return
		}
		strmEntries = recovered
	}
	if pipelineJobID != 0 && pipelineUsesOrganizer && len(strmEntries) == 0 && len(strmPaths) == 0 {
		if logger != nil {
			logger.Infof("[strm] 整理「%s」无新入库文件，跳过本次增量 STRM 生成（流水线 #%d）", firstNonEmpty(task.Name, fmt.Sprintf("#%d", taskIndex)), pipelineJobID)
		}
		setMediaPipelineState(pipelineJobID, database.MediaPipelineStageCompleted, database.MediaPipelineStatusSucceeded)
		return
	}
	for _, idx := range strmTasks {
		var err error
		if len(strmEntries) > 0 {
			if logger != nil {
				logger.Infof("[strm] 转存整理完成，启动增量 STRM 任务 #%d（%d 个新文件）", idx, len(strmEntries))
			}
			err = runQueuedStrmTaskForEntries(ctx, idx, strmEntries)
		} else if len(strmPaths) > 0 {
			if logger != nil {
				logger.Infof("[strm] 转存整理完成，启动增量 STRM 任务 #%d（%d 个新路径）", idx, len(strmPaths))
			}
			err = runQueuedStrmTaskForPaths(ctx, idx, strmPaths)
		} else {
			if logger != nil {
				logger.Infof("[strm] 转存整理完成，启动 STRM 任务 #%d", idx)
			}
			err = runQueuedStrmTask(ctx, idx)
		}
		if err != nil {
			markMediaPipelineFailed(pipelineJobID, database.MediaPipelineStageSTRM, "STRM_FAILED", err, false)
			if pipelineJobID == 0 {
				hexlog.New("error", "strm", "strm.post_share_failed").
					Narrative("转存后生成 STRM（任务 #%d）失败", idx).
					Group("STRM", hexlog.Mono("任务", fmt.Sprintf("#%d", idx))).
					Error(err).
					Data("error", err.Error()).
					Emit(store)
			}
			return
		}
	}
	setMediaPipelineState(pipelineJobID, database.MediaPipelineStageCompleted, database.MediaPipelineStatusSucceeded)
}

func strmEntriesForMediaPipeline(pipelineJobID uint, mediaType string, tmdbID int) ([]strm.MediaEntry, error) {
	records, err := store.ListSuccessfulOrganizerRecordsByPipeline(pipelineJobID)
	if err != nil {
		return nil, err
	}
	entries := make([]strm.MediaEntry, 0, len(records))
	for _, record := range records {
		path := strings.TrimSpace(record.CurrentPath)
		if path == "" {
			path = strings.TrimSpace(record.TargetPath)
		}
		if path == "" {
			continue
		}
		entries = append(entries, strm.MediaEntry{
			Path:          path,
			PickCode:      strings.TrimSpace(record.PickCode),
			MediaType:     mediaType,
			TMDBID:        tmdbID,
			PipelineJobID: pipelineJobID,
		})
	}
	return entries, nil
}

func setMediaPipelineState(pipelineJobID uint, stage, status string) {
	if pipelineJobID == 0 || store == nil {
		return
	}
	_ = store.UpdateMediaPipelineJob(pipelineJobID, map[string]any{
		"stage":         stage,
		"status":        status,
		"error_code":    "",
		"error_message": "",
	})
	if status == database.MediaPipelineStatusCancelled {
		_ = store.FailShareTransferSnapshotsByPipelineJob(pipelineJobID)
	}
	if status == database.MediaPipelineStatusSucceeded && stage == database.MediaPipelineStageCompleted {
		go enqueuePipelineArrivalNotification(pipelineJobID)
	}
	if status == database.MediaPipelineStatusSucceeded || status == database.MediaPipelineStatusCancelled {
		triggerSubscriptionSyncForPipeline(pipelineJobID)
	}
}

func enqueuePipelineArrivalNotification(pipelineJobID uint) {
	if pipelineJobID == 0 || store == nil {
		return
	}
	records, err := store.ListSuccessfulOrganizerRecordsByPipeline(pipelineJobID)
	if err != nil || len(records) == 0 {
		return
	}
	items := make([]notification.ArrivalItem, 0, len(records))
	for _, rec := range records {
		title := firstNonEmpty(strings.TrimSpace(rec.TMDBTitle), strings.TrimSpace(rec.TargetName), strings.TrimSpace(rec.OriginalName))
		if title == "" {
			continue
		}
		key := fmt.Sprintf("%s:%d", rec.MediaType, rec.TMDBID)
		if rec.TMDBID == 0 {
			key = title
		}
		epLabel := ""
		if strings.EqualFold(rec.MediaType, "tv") && rec.Episode > 0 {
			epLabel = fmt.Sprintf("S%02dE%02d", rec.Season, rec.Episode)
		}
		items = append(items, notification.ArrivalItem{
			Key:       key,
			Title:     title,
			MediaType: rec.MediaType,
			Episode:   epLabel,
		})
	}
	if len(items) > 0 {
		enqueueCoalescedArrivalNotification(items...)
	}
}

func markMediaPipelineFailed(pipelineJobID uint, stage, code string, err error, needsReview bool) {
	if pipelineJobID == 0 || store == nil {
		return
	}
	status := database.MediaPipelineStatusFailed
	if needsReview {
		status = database.MediaPipelineStatusNeedsReview
	}
	message := ""
	if err != nil {
		message = err.Error()
	}
	_ = store.UpdateMediaPipelineJob(pipelineJobID, map[string]any{
		"stage":         stage,
		"status":        status,
		"error_code":    code,
		"error_message": message,
	})
	// Release unfinished snapshots on failed jobs so unhinted organizer scans are not permanently blocked.
	if !needsReview {
		_ = store.FailShareTransferSnapshotsByPipelineJob(pipelineJobID)
	}
	evAction := "pipeline.failed"
	if needsReview {
		evAction = "pipeline.needs_review"
	}
	var job *database.MediaPipelineJob
	if loaded, lErr := store.GetMediaPipelineJob(pipelineJobID); lErr == nil {
		job = loaded
	}
	narrative := humanizePipelineFailureNarrative(job, pipelineJobID, stage, code, message, needsReview)
	ev := hexlog.New("error", "organizer", evAction).
		Narrative("%s", narrative).
		Group("诊断",
			hexlog.Mono("任务编号", fmt.Sprintf("#%d", pipelineJobID)),
			hexlog.F("阶段", pipelineStageLabel(stage)),
			hexlog.Mono("原因码", code),
		)
	if err != nil {
		ev.Error(err)
	}
	ev.Emit(store)
	triggerSubscriptionSyncForPipeline(pipelineJobID)
}

func pipelineJobDisplaySubject(job *database.MediaPipelineJob, pipelineJobID uint) string {
	if job != nil {
		title := strings.TrimSpace(firstNonEmpty(job.CanonicalTitle, job.OriginalTitle))
		if title != "" {
			if strings.EqualFold(job.MediaType, "tv") && job.SeasonNumber != nil && *job.SeasonNumber > 0 {
				return fmt.Sprintf("《%s 第%d季》", title, *job.SeasonNumber)
			}
			return fmt.Sprintf("《%s》", title)
		}
	}
	return fmt.Sprintf("转存整理 #%d", pipelineJobID)
}

func pipelineStageLabel(stage string) string {
	switch strings.ToLower(strings.TrimSpace(stage)) {
	case "transfer":
		return "网盘转存"
	case "organize":
		return "识别整理"
	case "strm":
		return "生成 STRM"
	default:
		return firstNonEmpty(stage, "处理")
	}
}

func humanizePipelineFailureNarrative(job *database.MediaPipelineJob, pipelineJobID uint, stage, code, message string, needsReview bool) string {
	subject := pipelineJobDisplaySubject(job, pipelineJobID)
	rawMsg := strings.TrimSpace(message)
	lowerMsg := strings.ToLower(rawMsg)

	switch strings.ToUpper(strings.TrimSpace(code)) {
	case "SNAPSHOT_IDENTITY_MISMATCH":
		return fmt.Sprintf("%s拦截了季数或剧名不匹配的文件，已暂停归档待人工确认", subject)
	case "STRM_TASK_MISSING":
		return fmt.Sprintf("%s未匹配到对应的 STRM 任务，请检查整理目标目录配置", subject)
	case "STRM_FAILED":
		return fmt.Sprintf("%s生成 STRM 失败", subject)
	case "TRANSFER_INTERRUPTED":
		return fmt.Sprintf("%s转存中途因服务重启中断，需人工确认或重试", subject)
	}

	switch {
	case strings.Contains(rawMsg, "不在待整理目录中"):
		return fmt.Sprintf("%s整理中止：收件箱里已找不到转存文件（可能已被移走或删除）", subject)
	case strings.Contains(lowerMsg, "no such file or directory"):
		return fmt.Sprintf("%s整理失败：来源目录不存在或已被删除", subject)
	case needsReview:
		return fmt.Sprintf("%s整理存在不确定项，已暂停归档待人工确认", subject)
	default:
		if strings.HasSuffix(subject, "》") {
			return fmt.Sprintf("%s%s失败", subject, pipelineStageLabel(stage))
		}
		return fmt.Sprintf("%s %s失败", subject, pipelineStageLabel(stage))
	}
}

func emitSubscriptionVerifyLogs(orgRep *subscription.OrganizingPollReport) {
	if orgRep == nil || store == nil {
		return
	}
	if orgRep.Fulfilled > 0 || orgRep.UpgradesRecycled > 0 {
		var narrative string
		switch {
		case orgRep.Fulfilled > 0 && orgRep.UpgradesRecycled > 0:
			narrative = fmt.Sprintf("订阅已入库：新补齐 %d 项，并将 %d 个旧版文件移入回收站", orgRep.Fulfilled, orgRep.UpgradesRecycled)
		case orgRep.Fulfilled > 0:
			narrative = fmt.Sprintf("订阅已入库：新补齐 %d 项", orgRep.Fulfilled)
		default:
			narrative = fmt.Sprintf("订阅洗版完成：%d 个旧版文件已移入回收站", orgRep.UpgradesRecycled)
		}
		ev := hexlog.New("success", "subscription", "sub.verify_done").
			Narrative("%s", narrative)
		if orgRep.Fulfilled > 0 {
			ev.Metric("新补齐", fmt.Sprintf("+%d 项", orgRep.Fulfilled), "good")
		}
		if orgRep.UpgradesRecycled > 0 {
			ev.Metric("回收旧版", fmt.Sprintf("%d 个", orgRep.UpgradesRecycled))
		}
		ev.Emit(store)
	}
	if orgRep.Reverted > 0 {
		hexlog.New("error", "subscription", "sub.upgrade_reverted").
			Narrative("有 %d 项订阅整理或洗版失败，已自动回退并保留原版本", orgRep.Reverted).
			Metric("已回退", fmt.Sprintf("%d 项", orgRep.Reverted), "bad").
			Emit(store)
	} else if len(orgRep.Warnings) > 0 {
		hexlog.New("error", "subscription", "sub.verify_warning").
			Narrative("订阅入库验证出现异常：%s", strings.Join(orgRep.Warnings, "；")).
			Emit(store)
	}
}

func triggerSubscriptionSyncForPipeline(pipelineJobID uint) {
	if pipelineJobID == 0 || store == nil {
		return
	}
	go func(jobID uint) {
		if store == nil {
			return
		}
		if !subscriptionTickMu.TryLock() {
			return
		}
		defer subscriptionTickMu.Unlock()
		svc, err := newSubscriptionServiceForRequest()
		if err != nil || svc == nil {
			return
		}
		orgRep, oErr := svc.PollOrganizingWanted(context.Background())
		if oErr != nil || orgRep == nil {
			return
		}
		emitSubscriptionVerifyLogs(orgRep)
	}(pipelineJobID)
}
