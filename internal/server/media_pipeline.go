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
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/strm"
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
	if err := json.Unmarshal([]byte(pipeline.STRMTaskIndexesJSON), &strmTasks); err != nil {
		markMediaPipelineFailed(pipeline.ID, pipeline.Stage, "PIPELINE_CONTEXT_INVALID", err, true)
		return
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
		cfg.Organizer.Tasks[pipeline.OrganizerTaskIndex],
		strmTasks,
		runOrganizer,
		pipeline.AutoOrganize,
		pipeline.AutoGenerateSTRM,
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
		taskLabel := formatLogTaskLabel(taskIndex, task.Name)
		hexlog.New("info", "organizer", "pipeline.organize_start").
			Narrative("分享转存完成，已启动识别整理任务 %s（来源：%s）", taskLabel, firstNonEmpty(task.SourcePath, "-")).
			Group("流水线",
				hexlog.F("整理任务", taskLabel),
				hexlog.Mono("来源目录", task.SourcePath),
				hexlog.Mono("流水线 ID", fmt.Sprintf("#%d", pipelineJobID)),
			).
			Emit(store)
		hint := organizer.MediaHint{PipelineJobID: pipelineJobID, TMDBID: tmdbID, MediaType: mediaType, SeasonNumber: seasonNumber, SnapshotID: snapshotID}
		result, err := runQueuedOrganizerTask(ctx, taskIndex, &hint)
		if err != nil {
			var contextErr *organizer.MediaContextError
			if errors.As(err, &contextErr) {
				markMediaPipelineFailed(pipelineJobID, database.MediaPipelineStageOrganize, contextErr.Code, err, true)
			} else {
				markMediaPipelineFailed(pipelineJobID, database.MediaPipelineStageOrganize, "ORGANIZE_FAILED", err, false)
			}
			hexlog.New("error", "organizer", "organizer.post_share_failed").
				Narrative("分享转存后的识别整理任务 %s 执行失败", taskLabel).
				Group("流水线", hexlog.F("整理任务", taskLabel), hexlog.Mono("流水线 ID", fmt.Sprintf("#%d", pipelineJobID))).
				Error(err).
				Data("error", err.Error()).
				Emit(store)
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
		hexlog.New("warn", "strm", "pipeline.strm_missing").
			Narrative("分享转存后未匹配到对应的 STRM 任务，已跳过自动生成").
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
		hexlog.New("info", "strm", "pipeline.strm_skipped").
			Narrative("整理任务 %s 本次无新入库文件，已跳过分享后增量 STRM 生成", formatLogTaskLabel(taskIndex, task.Name)).
			Group("流水线", hexlog.F("整理任务", formatLogTaskLabel(taskIndex, task.Name)), hexlog.Mono("流水线 ID", fmt.Sprintf("#%d", pipelineJobID))).
			Emit(store)
		setMediaPipelineState(pipelineJobID, database.MediaPipelineStageCompleted, database.MediaPipelineStatusSucceeded)
		return
	}
	for _, idx := range strmTasks {
		var err error
		if len(strmEntries) > 0 {
			hexlog.New("info", "strm", "pipeline.strm_start").
				Narrative("分享转存后已启动增量 STRM 任务 #%d，待处理 %d 个新文件", idx, len(strmEntries)).
				Metric("新文件", fmt.Sprintf("%d 个", len(strmEntries))).
				Group("流水线", hexlog.Mono("STRM 任务", fmt.Sprintf("#%d", idx)), hexlog.Mono("流水线 ID", fmt.Sprintf("#%d", pipelineJobID))).
				Emit(store)
			err = runQueuedStrmTaskForEntries(ctx, idx, strmEntries)
		} else if len(strmPaths) > 0 {
			hexlog.New("info", "strm", "pipeline.strm_start").
				Narrative("分享转存后已启动增量 STRM 任务 #%d，待处理 %d 个新路径", idx, len(strmPaths)).
				Metric("新路径", fmt.Sprintf("%d 个", len(strmPaths))).
				Group("流水线", hexlog.Mono("STRM 任务", fmt.Sprintf("#%d", idx)), hexlog.Mono("流水线 ID", fmt.Sprintf("#%d", pipelineJobID))).
				Emit(store)
			err = runQueuedStrmTaskForPaths(ctx, idx, strmPaths)
		} else {
			hexlog.New("info", "strm", "pipeline.strm_start").
				Narrative("分享转存后已启动全量 STRM 任务 #%d", idx).
				Group("流水线", hexlog.Mono("STRM 任务", fmt.Sprintf("#%d", idx)), hexlog.Mono("流水线 ID", fmt.Sprintf("#%d", pipelineJobID))).
				Emit(store)
			err = runQueuedStrmTask(ctx, idx)
		}
		if err != nil {
			markMediaPipelineFailed(pipelineJobID, database.MediaPipelineStageSTRM, "STRM_FAILED", err, false)
			hexlog.New("error", "strm", "strm.post_share_failed").
				Narrative("分享转存后的 STRM 任务 #%d 生成失败", idx).
				Group("流水线", hexlog.Mono("STRM 任务", fmt.Sprintf("#%d", idx)), hexlog.Mono("流水线 ID", fmt.Sprintf("#%d", pipelineJobID))).
				Error(err).
				Data("error", err.Error()).
				Emit(store)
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
}
