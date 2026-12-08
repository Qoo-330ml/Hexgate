package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/driver115"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/internal/playbackstate"
	"github.com/Qoo-330ml/Hexgate/internal/strm"
)

type shareTransferResult struct {
	ShareCode       string   `json:"share_code"`
	ReceiveCode     string   `json:"receive_code"`
	SavePath        string   `json:"save_path"`
	ReceivedFileIDs []string `json:"received_file_ids"`
	AlreadyReceived bool     `json:"already_received"`
	OrganizerTask   int      `json:"organizer_task"`
	StrmTasks       []int    `json:"strm_tasks"`
	PipelineJobID   uint     `json:"pipeline_job_id"`
}

var (
	shareTransferShareCodeRE        = regexp.MustCompile(`(?i)(?:115(?:cdn)?\.com/)?s/([a-z0-9]+)`)
	shareTransferQueryCodeRE        = regexp.MustCompile(`(?i)(?:password|pwd|receive_code)=([a-z0-9]+)`)
	shareTransferFragmentCodeRE     = regexp.MustCompile(`(?i)#([a-z0-9]{4,})(?:\s|$)`)
	shareTransferLabeledCodeRE      = regexp.MustCompile(`(?i)(?:访问(?:码|密码)|提取码|密码)\s*[:：]?\s*([a-z0-9]+)`)
	shareTransferReceiveCodeValueRE = regexp.MustCompile(`(?i)^[a-z0-9]+$`)
)

type postShareTransferJob struct {
	PipelineJobID    uint
	TaskIndex        int
	Task             gcfg.OrganizerTask
	StrmTasks        []int
	AutoOrganize     bool
	AutoGenerateStrm bool
	TMDBID           int
	MediaType        string
	SeasonNumber     *int
	SnapshotID       uint
}

type postShareTransferQueue struct {
	mu       sync.Mutex
	cond     *sync.Cond
	buckets  map[string]*postShareTransferBucket
	ready    []string
	started  bool
	active   bool
	debounce time.Duration
	maxWait  time.Duration
	runner   func(postShareTransferJob)
}

type postShareTransferBucket struct {
	job      postShareTransferJob
	key      string
	ready    bool
	timer    *time.Timer
	maxTimer *time.Timer
}

func newPostShareTransferQueue(runner func(postShareTransferJob)) *postShareTransferQueue {
	q := &postShareTransferQueue{
		buckets:  make(map[string]*postShareTransferBucket),
		debounce: 15 * time.Second,
		maxWait:  60 * time.Second,
		runner:   runner,
	}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *postShareTransferQueue) Enqueue(job postShareTransferJob) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	key := postShareTransferJobKey(job)
	if bucket := q.buckets[key]; bucket != nil {
		bucket.job = mergePostShareTransferJobs(bucket.job, job)
		if bucket.timer != nil {
			bucket.timer.Reset(q.debounce)
		}
		return q.queuePositionLocked(key)
	}
	bucket := &postShareTransferBucket{job: job, key: key}
	q.buckets[key] = bucket
	bucket.timer = time.AfterFunc(q.debounce, func() { q.markReady(key) })
	bucket.maxTimer = time.AfterFunc(q.maxWait, func() { q.markReady(key) })
	position := q.queuePositionLocked(key)
	if q.active {
		position++
	}
	if !q.started {
		q.started = true
		go q.run()
	}
	q.cond.Signal()
	return position
}

func (q *postShareTransferQueue) run() {
	for {
		q.mu.Lock()
		for len(q.ready) == 0 {
			q.cond.Wait()
		}
		key := q.ready[0]
		copy(q.ready, q.ready[1:])
		q.ready = q.ready[:len(q.ready)-1]
		bucket := q.buckets[key]
		if bucket == nil {
			q.mu.Unlock()
			continue
		}
		delete(q.buckets, key)
		if bucket.timer != nil {
			bucket.timer.Stop()
		}
		if bucket.maxTimer != nil {
			bucket.maxTimer.Stop()
		}
		job := bucket.job
		q.active = true
		q.mu.Unlock()

		q.runner(job)

		q.mu.Lock()
		q.active = false
		q.mu.Unlock()
	}
}

func (q *postShareTransferQueue) markReady(key string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	bucket := q.buckets[key]
	if bucket == nil || bucket.ready {
		return
	}
	bucket.ready = true
	q.ready = append(q.ready, key)
	q.cond.Signal()
}

func (q *postShareTransferQueue) queuePositionLocked(key string) int {
	position := len(q.ready) + 1
	for existingKey, bucket := range q.buckets {
		if existingKey == key {
			return position
		}
		if !bucket.ready {
			position++
		}
	}
	return position
}

func postShareTransferJobKey(job postShareTransferJob) string {
	if job.PipelineJobID != 0 {
		return fmt.Sprintf("pipeline:%d", job.PipelineJobID)
	}
	return strings.Join([]string{
		strings.TrimSpace(job.Task.DriverName),
		fmt.Sprint(job.TaskIndex),
		clean115Path(job.Task.SourcePath),
		fmt.Sprint(job.SnapshotID),
	}, "|")
}

func mergePostShareTransferJobs(existing, next postShareTransferJob) postShareTransferJob {
	existing.AutoOrganize = existing.AutoOrganize || next.AutoOrganize
	existing.AutoGenerateStrm = existing.AutoGenerateStrm || next.AutoGenerateStrm
	existing.StrmTasks = mergeIntSets(existing.StrmTasks, next.StrmTasks)
	existing.TMDBID, existing.MediaType, existing.SeasonNumber = mergeMediaHint(
		existing.TMDBID, existing.MediaType, existing.SeasonNumber,
		next.TMDBID, next.MediaType, next.SeasonNumber,
	)
	return existing
}

func mergeIntSets(a, b []int) []int {
	seen := make(map[int]bool, len(a)+len(b))
	merged := make([]int, 0, len(a)+len(b))
	for _, value := range append(a, b...) {
		if seen[value] {
			continue
		}
		seen[value] = true
		merged = append(merged, value)
	}
	sort.Ints(merged)
	return merged
}

func mergeMediaHint(aID int, aType string, aSeason *int, bID int, bType string, bSeason *int) (int, string, *int) {
	if aID == 0 && strings.TrimSpace(aType) == "" && aSeason == nil {
		return bID, bType, bSeason
	}
	if bID == 0 && strings.TrimSpace(bType) == "" && bSeason == nil {
		return aID, aType, aSeason
	}
	if aID == bID && strings.TrimSpace(aType) == strings.TrimSpace(bType) && sameOptionalInt(aSeason, bSeason) {
		return aID, aType, aSeason
	}
	return 0, "", nil
}

func sameOptionalInt(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

var shareTransferPostQueue = newPostShareTransferQueue(runPostShareTransferJob)

func receiveShareTransferPublic(c *gin.Context) {
	handleShareTransfer(c, true)
}

func receiveShareTransferAuthed(c *gin.Context) {
	handleShareTransfer(c, false)
}

func handleShareTransfer(c *gin.Context, requireAPIKey bool) {
	req, err := readShareTransferRequest(c)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	result, err := runShareTransfer(ctx, req, requireAPIKey)
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "API Key") || strings.Contains(err.Error(), "未启用") {
			status = http.StatusUnauthorized
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message": "分享转存已接收，后续识别整理/STRM 将在后台执行",
		"data":    result,
	})
}

func runShareTransfer(ctx context.Context, req shareTransferRequest, requireAPIKey bool) (out shareTransferResult, retErr error) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		return shareTransferResult{}, fmt.Errorf("加载配置失败: %w", err)
	}
	st := cfg.Organizer.ShareTransfer
	if !st.Enabled {
		return shareTransferResult{}, fmt.Errorf("分享转存未启用")
	}
	if requireAPIKey {
		expectedKey := strings.TrimSpace(cfg.System.WebhookAPIKey)
		if expectedKey == "" {
			return shareTransferResult{}, fmt.Errorf("外部分享转存 API Key 未配置")
		}
		if req.Key != expectedKey {
			return shareTransferResult{}, fmt.Errorf("分享转存 API Key 无效")
		}
	}

	savePath := strings.TrimSpace(req.SavePath)
	if savePath == "" {
		savePath = strings.TrimSpace(st.SavePath)
	}
	taskIndex, task, err := findOrganizerTaskBySourcePath(cfg, savePath)
	if err != nil {
		return shareTransferResult{}, err
	}
	if !task.Enabled {
		return shareTransferResult{}, fmt.Errorf("保存路径匹配的识别整理任务未启用: %s", savePath)
	}
	var strmTasks []int
	if st.AutoGenerateStrm {
		strmTasks = matchingStrmTaskIndexes(cfg, task)
	}
	pipelineJob, err := buildMediaPipelineJob(req, taskIndex, strmTasks, st.AutoOrganize, st.AutoGenerateStrm)
	if err != nil {
		return shareTransferResult{}, err
	}
	if store == nil {
		return shareTransferResult{}, fmt.Errorf("媒体流水线数据库未初始化")
	}
	if err := store.CreateMediaPipelineJob(pipelineJob); err != nil {
		return shareTransferResult{}, fmt.Errorf("创建媒体流水线任务失败: %w", err)
	}
	defer func() {
		if retErr == nil {
			return
		}
		_ = store.UpdateMediaPipelineJob(pipelineJob.ID, map[string]any{
			"status":        database.MediaPipelineStatusFailed,
			"error_code":    "TRANSFER_FAILED",
			"error_message": retErr.Error(),
		})
	}()

	shareCode, receiveCode, err := parse115ShareLink(req.Link)
	if err != nil {
		return shareTransferResult{}, err
	}

	drv, err := buildShareTransferDriver(cfg, task.DriverName)
	if err != nil {
		return shareTransferResult{}, err
	}

	dstDir, err := ensure115Dir(ctx, drv, savePath)
	if err != nil {
		return shareTransferResult{}, fmt.Errorf("准备保存目录失败: %w", err)
	}

	snap, fileIDs, err := getRootShareSnapWithRetry(ctx, drv, shareCode, receiveCode)
	if err != nil {
		return shareTransferResult{}, fmt.Errorf("读取分享内容失败: %w", err)
	}
	if len(fileIDs) == 0 {
		return shareTransferResult{}, fmt.Errorf("分享链接中没有可转存的文件（快照条目 %d 个，但没有解析到文件 ID）", len(snap.Data.List))
	}

	receiveResp, err := drv.ShareReceive(ctx, shareCode, receiveCode, dstDir.ID, fileIDs...)
	alreadyReceived := false
	var receivedIDs []string
	if err != nil && isShareAlreadyReceived(err) {
		alreadyReceived = true
		store.LogSystem("info", "organizer", fmt.Sprintf("分享已接收过，继续后续流程: %s -> %s", shareCode, savePath))
	} else if err != nil {
		return shareTransferResult{}, fmt.Errorf("接收分享失败: %w", err)
	}
	if receiveResp != nil {
		receivedIDs = receiveResp.Data.FileIDs
		if len(receivedIDs) == 0 && receiveResp.Data.FileID != "" {
			receivedIDs = []string{receiveResp.Data.FileID}
		}
	}

	result := shareTransferResult{
		ShareCode:       shareCode,
		ReceiveCode:     receiveCode,
		SavePath:        savePath,
		ReceivedFileIDs: receivedIDs,
		AlreadyReceived: alreadyReceived,
		OrganizerTask:   taskIndex,
		PipelineJobID:   pipelineJob.ID,
	}
	result.StrmTasks = strmTasks

	store.LogSystem("success", "organizer", formatShareTransferCompletionMessage(result, len(fileIDs), st.AutoOrganize, st.AutoGenerateStrm))
	snapshotID := recordPendingShareTransferSnapshot(taskIndex, savePath, shareCode, receiveCode, pipelineJob.ID, snap)
	autoOrganize := st.AutoOrganize && snapshotID != 0
	if st.AutoOrganize && !autoOrganize {
		store.LogSystem("error", "organizer", "分享转存快照记录失败，已跳过自动整理以避免处理其他资源")
	}
	if err := markMediaPipelineTransferred(pipelineJob.ID, snapshotID, st.AutoOrganize, st.AutoGenerateStrm); err != nil {
		return shareTransferResult{}, err
	}

	if (autoOrganize || st.AutoGenerateStrm) && !(st.AutoOrganize && snapshotID == 0) {
		enqueuePostShareTransferFlow(postShareTransferJob{
			TaskIndex:        taskIndex,
			Task:             task,
			StrmTasks:        result.StrmTasks,
			AutoOrganize:     autoOrganize,
			AutoGenerateStrm: st.AutoGenerateStrm,
			SnapshotID:       snapshotID,
			PipelineJobID:    pipelineJob.ID,
		})
	}

	return result, nil
}

func enqueuePostShareTransferFlow(job postShareTransferJob) {
	position := shareTransferPostQueue.Enqueue(job)
	if position > 1 && store != nil {
		store.LogSystem("info", "organizer", fmt.Sprintf("分享转存后置任务已排队 | 识别整理任务=%d | 队列位置=%d", job.TaskIndex, position))
	}
}

func formatShareTransferCompletionMessage(result shareTransferResult, requestedFiles int, autoOrganize, autoGenerateStrm bool) string {
	status := "完成"
	if result.AlreadyReceived {
		status = "已存在"
	}
	return fmt.Sprintf(
		"分享转存%s | 分享码=%s | 保存目录=%s | 请求接收=%d | 实际接收=%d | 识别整理任务=%d | STRM任务=%v | 自动整理=%t | 自动STRM=%t",
		status,
		result.ShareCode,
		result.SavePath,
		requestedFiles,
		len(result.ReceivedFileIDs),
		result.OrganizerTask,
		result.StrmTasks,
		autoOrganize,
		autoGenerateStrm,
	)
}

func recordPendingShareTransferSnapshot(taskIndex int, savePath, shareCode, receiveCode string, pipelineJobID uint, snap *sdkdriver.ShareSnapResp) uint {
	if store == nil || snap == nil {
		return 0
	}
	return recordPendingShareTransferTopLevel(taskIndex, savePath, shareCode, receiveCode, pipelineJobID, extractShareTopLevelNames(snap))
}

func recordPendingShareTransferTopLevel(taskIndex int, savePath, shareCode, receiveCode string, pipelineJobID uint, topLevel []string) uint {
	if store == nil {
		return 0
	}
	if len(topLevel) == 0 {
		return 0
	}
	payload, err := json.Marshal(topLevel)
	if err != nil {
		store.LogSystem("warn", "organizer", fmt.Sprintf("分享转存结构记录失败: %v", err))
		return 0
	}
	snapshot := &database.ShareTransferSnapshot{
		PipelineJobID: pipelineJobID,
		ShareCode:     shareCode,
		ReceiveCode:   receiveCode,
		SavePath:      clean115Path(savePath),
		TaskIndex:     taskIndex,
		TopLevelJSON:  string(payload),
		Status:        "pending",
	}
	if err := store.CreateShareTransferSnapshot(snapshot); err != nil {
		store.LogSystem("warn", "organizer", fmt.Sprintf("分享转存结构记录失败: %v", err))
		return 0
	}
	return snapshot.ID
}

func runQueuedOrganizerTask(ctx context.Context, taskIndex int, hint *organizer.MediaHint) (organizer.RunResult, error) {
	if orgService == nil {
		return organizer.RunResult{}, fmt.Errorf("识别整理服务未初始化")
	}
	loggedWait := false
	for {
		result, err := orgService.RunTaskBlockingWithResultAndHint(ctx, taskIndex, hint)
		if !isTaskAlreadyRunningError(err) {
			return result, err
		}
		if !loggedWait {
			store.LogSystem("info", "organizer", fmt.Sprintf("分享转存后置整理任务 #%d 等待已有识别整理任务完成", taskIndex))
			loggedWait = true
		}
		if err := sleepOrDone(ctx, 5*time.Second); err != nil {
			return organizer.RunResult{}, err
		}
	}
}

func runQueuedStrmTaskForPaths(ctx context.Context, taskIndex int, paths []string) error {
	return runQueuedStrmTaskForEntries(ctx, taskIndex, strmEntriesFromPaths(paths))
}

func runQueuedStrmTaskForEntries(ctx context.Context, taskIndex int, entries []strm.MediaEntry) error {
	loggedWait := false
	for {
		err := runStrmTaskForEntriesBlocking(ctx, taskIndex, entries)
		if !isTaskAlreadyRunningError(err) {
			return err
		}
		if !loggedWait {
			store.LogSystem("info", "strm", fmt.Sprintf("分享转存后置 STRM 任务 #%d 等待已有 STRM 任务完成", taskIndex))
			loggedWait = true
		}
		if err := sleepOrDone(ctx, 5*time.Second); err != nil {
			return err
		}
	}
}

func runQueuedStrmTask(ctx context.Context, taskIndex int) error {
	loggedWait := false
	for {
		err := runStrmTaskBlocking(ctx, taskIndex)
		if !isTaskAlreadyRunningError(err) {
			return err
		}
		if !loggedWait {
			store.LogSystem("info", "strm", fmt.Sprintf("分享转存后置 STRM 任务 #%d 等待已有 STRM 任务完成", taskIndex))
			loggedWait = true
		}
		if err := sleepOrDone(ctx, 5*time.Second); err != nil {
			return err
		}
	}
}

func isTaskAlreadyRunningError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "正在运行")
}

func sleepOrDone(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func getRootShareSnapWithRetry(ctx context.Context, drv *driver115.Driver115, shareCode, receiveCode string) (*sdkdriver.ShareSnapResp, []string, error) {
	return getRootShareSnapWithRetryFunc(ctx, func() (*sdkdriver.ShareSnapResp, error) {
		return getRootShareSnap(drv, shareCode, receiveCode)
	})
}

func getRootShareSnapWithRetryFunc(ctx context.Context, fetch func() (*sdkdriver.ShareSnapResp, error)) (*sdkdriver.ShareSnapResp, []string, error) {
	var lastSnap *sdkdriver.ShareSnapResp
	var lastErr error
	for attempt := 1; attempt <= 5; attempt++ {
		snap, err := fetch()
		if err == nil {
			fileIDs := extractShareFileIDs(snap)
			if len(fileIDs) > 0 {
				if attempt > 1 {
					store.LogSystem("info", "organizer", fmt.Sprintf("分享快照第 %d 次读取成功", attempt))
				}
				return snap, fileIDs, nil
			}
			lastSnap = snap
			lastErr = fmt.Errorf("快照条目 %d 个，但没有解析到文件 ID", len(snap.Data.List))
		} else {
			lastErr = err
			if isShareRiskBlocked(err) {
				return lastSnap, nil, err
			}
		}
		if attempt < 5 {
			store.LogSystem("warn", "organizer", fmt.Sprintf("分享快照第 %d 次读取未就绪: %v，准备重试", attempt, lastErr))
			if err := sleepWithContext(ctx, time.Duration(attempt)*1500*time.Millisecond); err != nil {
				return lastSnap, nil, err
			}
		}
	}
	if lastSnap != nil {
		return lastSnap, nil, nil
	}
	return nil, nil, lastErr
}

func isShareRiskBlocked(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sdkdriver.ErrRiskBlocked) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "<!doctypehtml") &&
		strings.Contains(msg, "<title>405</title>") &&
		(strings.Contains(msg, "errors.aliyun.com") || strings.Contains(msg, "request has been blocked") || strings.Contains(msg, "访问被阻断"))
}

func getRootShareSnap(drv *driver115.Driver115, shareCode, receiveCode string) (*sdkdriver.ShareSnapResp, error) {
	snap, err := drv.GetShareSnap(shareCode, receiveCode, "0", sdkdriver.QueryLimit(1000))
	if err != nil {
		return nil, err
	}
	if shareSnapHasFileID(snap) || len(snap.Data.List) > 0 {
		return snap, nil
	}
	emptyCIDSnap, emptyCIDErr := drv.GetShareSnap(shareCode, receiveCode, "", sdkdriver.QueryLimit(1000))
	if emptyCIDErr != nil {
		return snap, nil
	}
	if shareSnapHasFileID(emptyCIDSnap) || len(emptyCIDSnap.Data.List) > len(snap.Data.List) {
		return emptyCIDSnap, nil
	}
	return snap, nil
}

func extractShareFileIDs(snap *sdkdriver.ShareSnapResp) []string {
	if snap == nil {
		return nil
	}
	fileIDs := make([]string, 0, len(snap.Data.List))
	seen := map[string]bool{}
	for _, file := range snap.Data.List {
		fileID := shareFileReceiveID(file)
		if fileID != "" && !seen[fileID] {
			seen[fileID] = true
			fileIDs = append(fileIDs, fileID)
		}
	}
	if len(fileIDs) == 0 && snap.Data.Shareinfo.SnapID != "" {
		fileIDs = append(fileIDs, snap.Data.Shareinfo.SnapID)
		store.LogSystem("warn", "organizer", fmt.Sprintf("分享快照列表未解析到文件 ID，尝试使用 snap_id 接收: %s", snap.Data.Shareinfo.SnapID))
	}
	return fileIDs
}

func extractShareTopLevelNames(snap *sdkdriver.ShareSnapResp) []string {
	if snap == nil {
		return nil
	}
	names := make([]string, 0, len(snap.Data.List))
	seen := map[string]bool{}
	for _, file := range snap.Data.List {
		name := strings.TrimSpace(file.FileName)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func shareSnapHasFileID(snap *sdkdriver.ShareSnapResp) bool {
	if snap == nil {
		return false
	}
	return len(extractShareFileIDs(snap)) > 0
}

func shareFileReceiveID(file sdkdriver.ShareFile) string {
	for _, id := range []string{file.FileID, file.FileIDAlt, string(file.ID), string(file.CategoryID)} {
		id = strings.TrimSpace(id)
		if id != "" && id != "0" {
			return id
		}
	}
	return ""
}

func isShareAlreadyReceived(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "文件已接收") ||
		strings.Contains(msg, "已接收") ||
		strings.Contains(msg, "已经转存过") ||
		strings.Contains(msg, "4200045") ||
		strings.Contains(msg, "4100024")
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func buildShareTransferDriver(cfg *gcfg.Config, driverName string) (*driver115.Driver115, error) {
	ref := cfg.FindIdleDualDriverByName(driverName, playbackstate.HasActiveAccount)
	if ref == nil || ref.Cookie == nil {
		return nil, fmt.Errorf("分享转存需要可用的 Cookie 驱动")
	}
	d := &driver115.Driver115{}
	d.SetAccountName(ref.Cookie.Name)
	d.SetQPS(cfg.Cookies.QPS)
	d.FromJSON([]byte(`{"cookie":"` + ref.Cookie.Cookie + `"}`))
	if err := d.LoginCheck(); err != nil {
		return nil, fmt.Errorf("Cookie 登录失败: %w", err)
	}
	return d, nil
}

func findOrganizerTaskBySourcePath(cfg *gcfg.Config, savePath string) (int, gcfg.OrganizerTask, error) {
	normalized := clean115Path(savePath)
	if normalized == "" {
		return -1, gcfg.OrganizerTask{}, fmt.Errorf("保存路径不能为空")
	}
	for i, task := range cfg.Organizer.Tasks {
		if clean115Path(task.SourcePath) == normalized {
			return i, task, nil
		}
	}
	return -1, gcfg.OrganizerTask{}, fmt.Errorf("保存路径必须是识别整理任务的来源目录: %s", savePath)
}

func parse115ShareLink(raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", fmt.Errorf("缺少分享链接")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}

	u, err := url.Parse(raw)
	if err == nil {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		for i, part := range parts {
			if part == "s" && i+1 < len(parts) {
				shareCode := strings.TrimSpace(parts[i+1])
				receiveCode := parse115ReceiveCode(raw, u)
				if shareCode != "" && receiveCode != "" {
					return shareCode, receiveCode, nil
				}
			}
		}
	}

	if shareMatch := shareTransferShareCodeRE.FindStringSubmatch(raw); len(shareMatch) == 2 {
		if receiveCode := parse115ReceiveCode(raw, nil); receiveCode != "" {
			return shareMatch[1], receiveCode, nil
		}
	}
	return "", "", fmt.Errorf("无法解析 115 分享链接，请确认链接包含分享码和提取码")
}

func parse115ReceiveCode(raw string, parsed *url.URL) string {
	if parsed != nil {
		for _, key := range []string{"password", "pwd", "receive_code"} {
			if value := strings.TrimSpace(parsed.Query().Get(key)); value != "" {
				return value
			}
		}
		if value := strings.TrimSpace(parsed.Fragment); is115ReceiveCode(value) {
			return value
		}
	}

	if match := shareTransferQueryCodeRE.FindStringSubmatch(raw); len(match) == 2 {
		return match[1]
	}
	if match := shareTransferFragmentCodeRE.FindStringSubmatch(raw); len(match) == 2 {
		return match[1]
	}
	if match := shareTransferLabeledCodeRE.FindStringSubmatch(raw); len(match) == 2 {
		return match[1]
	}
	return ""
}

func is115ReceiveCode(value string) bool {
	if len(value) < 4 {
		return false
	}
	return shareTransferReceiveCodeValueRE.MatchString(value)
}

func ensure115Dir(ctx context.Context, drv *driver115.Driver115, path string) (*models.File, error) {
	path = clean115Path(path)
	if path == "" {
		return &models.File{ID: "0", Name: "/", IsDirFlag: 1}, nil
	}
	if existing, err := drv.GetFileByPath(ctx, path); err == nil {
		if !existing.IsDir() {
			return nil, fmt.Errorf("路径已存在但不是目录: %s", path)
		}
		return existing, nil
	}

	parentID := "0"
	currentPath := ""
	var current *models.File
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." {
			continue
		}
		currentPath = sourcePath(currentPath, part)
		existing, err := drv.GetFileByPath(ctx, currentPath)
		if err == nil {
			if !existing.IsDir() {
				return nil, fmt.Errorf("路径已存在但不是目录: %s", currentPath)
			}
			parentID = existing.ID
			current = existing
			continue
		}
		created, err := drv.MakeDir(ctx, parentID, part)
		if err != nil {
			return nil, err
		}
		parentID = created.ID
		current = created
	}
	return current, nil
}

func matchingStrmTaskIndexes(cfg *gcfg.Config, task gcfg.OrganizerTask) []int {
	targets := []string{task.MovieDestPath, task.TVDestPath}
	var indexes []int
	for i, st := range cfg.Strm.Tasks {
		if !st.Enabled || st.Path == "" {
			continue
		}
		strmPath := clean115Path(st.Path)
		for _, target := range targets {
			targetPath := clean115Path(target)
			if strmPath == targetPath || isPathWithin(strmPath, targetPath) || isPathWithin(targetPath, strmPath) {
				indexes = append(indexes, i)
				break
			}
		}
	}
	sort.Ints(indexes)
	return indexes
}

func clean115Path(path string) string {
	path = strings.TrimSpace(path)
	if path == "" || path == "/" {
		return ""
	}
	cleaned := filepath.ToSlash(filepath.Clean(path))
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "." {
		return ""
	}
	return strings.Trim(cleaned, "/")
}

func sourcePath(base, name string) string {
	base = clean115Path(base)
	name = strings.Trim(name, "/")
	if base == "" {
		return name
	}
	if name == "" {
		return base
	}
	return base + "/" + name
}

func isPathWithin(path, parent string) bool {
	path = clean115Path(path)
	parent = clean115Path(parent)
	return parent != "" && strings.HasPrefix(path+"/", parent+"/")
}
