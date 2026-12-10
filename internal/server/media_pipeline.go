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
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/strm"
)

func recoverMediaPipelineJobs() {
	if store == nil {
		return
	}
	if err := store.MarkInterruptedMediaPipelineTransfersNeedsReview(); err != nil {
		store.LogSystem("warn", "organizer", fmt.Sprintf("标记中断的媒体流水线失败 | 错误=%v", err))
	}
	jobs, err := store.ListRecoverableMediaPipelineJobs()
	if err != nil {
		store.LogSystem("warn", "organizer", fmt.Sprintf("加载待恢复媒体流水线失败 | 错误=%v", err))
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
		store.LogSystem("info", "organizer", fmt.Sprintf("启动时已恢复未完成的媒体流水线 | 数量=%d", len(jobs)))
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
		store.LogSystem("error", "organizer", fmt.Sprintf("加载媒体流水线任务失败 | 流水线=#%d | 错误=%v", job.PipelineJobID, err))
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
		store.LogSystem("error", "organizer", fmt.Sprintf("更新媒体流水线任务状态失败 | 流水线=#%d | 错误=%v", pipeline.ID, err))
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
		store.LogSystem("info", "organizer", fmt.Sprintf("分享转存后启动识别整理 | 任务=%s | 来源=%s", formatLogTaskLabel(taskIndex, task.Name), firstNonEmpty(task.SourcePath, "-")))
		hint := organizer.MediaHint{PipelineJobID: pipelineJobID, TMDBID: tmdbID, MediaType: mediaType, SeasonNumber: seasonNumber, SnapshotID: snapshotID}
		result, err := runQueuedOrganizerTask(ctx, taskIndex, &hint)
		if err != nil {
			var contextErr *organizer.MediaContextError
			if errors.As(err, &contextErr) {
				markMediaPipelineFailed(pipelineJobID, database.MediaPipelineStageOrganize, contextErr.Code, err, true)
			} else {
				markMediaPipelineFailed(pipelineJobID, database.MediaPipelineStageOrganize, "ORGANIZE_FAILED", err, false)
			}
			store.LogSystem("error", "organizer", fmt.Sprintf("分享转存后识别整理失败 | 任务=%s | 错误=%v", formatLogTaskLabel(taskIndex, task.Name), err))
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
		store.LogSystem("warn", "strm", fmt.Sprintf("分享转存后未找到匹配的 STRM 任务 | 整理任务=%s | 电影目标=%s | 剧集目标=%s", formatLogTaskLabel(taskIndex, task.Name), firstNonEmpty(task.MovieDestPath, "-"), firstNonEmpty(task.TVDestPath, "-")))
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
		store.LogSystem("info", "strm", fmt.Sprintf("分享转存后跳过增量 STRM | 整理任务=%s | 原因=本次没有新整理成功的文件", formatLogTaskLabel(taskIndex, task.Name)))
		setMediaPipelineState(pipelineJobID, database.MediaPipelineStageCompleted, database.MediaPipelineStatusSucceeded)
		return
	}
	for _, idx := range strmTasks {
		var err error
		if len(strmEntries) > 0 {
			store.LogSystem("info", "strm", fmt.Sprintf("分享转存后启动增量 STRM | 任务=#%d | 本次文件=%d", idx, len(strmEntries)))
			err = runQueuedStrmTaskForEntries(ctx, idx, strmEntries)
		} else if len(strmPaths) > 0 {
			store.LogSystem("info", "strm", fmt.Sprintf("分享转存后启动增量 STRM | 任务=#%d | 本次文件=%d", idx, len(strmPaths)))
			err = runQueuedStrmTaskForPaths(ctx, idx, strmPaths)
		} else {
			store.LogSystem("info", "strm", fmt.Sprintf("分享转存后启动全量 STRM | 任务=#%d", idx))
			err = runQueuedStrmTask(ctx, idx)
		}
		if err != nil {
			markMediaPipelineFailed(pipelineJobID, database.MediaPipelineStageSTRM, "STRM_FAILED", err, false)
			store.LogSystem("error", "strm", fmt.Sprintf("分享转存后 STRM 生成失败 | 任务=#%d | 错误=%v", idx, err))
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
