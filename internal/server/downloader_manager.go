package server

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func loadDownloaderCatalogForRequest(c *gin.Context) (*serverDownloaderCatalog, string, bool) {
	instanceID := strings.TrimSpace(c.Param("instance_id"))
	if instanceID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "下载器实例 ID 不能为空"})
		return nil, "", false
	}
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return nil, "", false
	}
	return &serverDownloaderCatalog{cfg: cfg}, instanceID, true
}

func normalizeRequestHashes(single string, list []string) []string {
	seen := make(map[string]struct{}, len(list)+1)
	out := make([]string, 0, len(list)+1)
	add := func(raw string) {
		h := strings.ToLower(strings.TrimSpace(raw))
		if h == "" {
			return
		}
		if _, dup := seen[h]; dup {
			return
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	if strings.TrimSpace(single) != "" {
		add(single)
	}
	for _, item := range list {
		add(item)
	}
	return out
}

func getDownloaderTaskDetailHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	hash := strings.ToLower(strings.TrimSpace(c.Param("hash")))
	if hash == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "种子 info_hash 不能为空"})
		return
	}
	includeFiles := c.Query("include_files") != "0" && c.Query("include_files") != "false"
	includeTrackers := c.Query("include_trackers") != "0" && c.Query("include_trackers") != "false"
	includePeers := c.Query("include_peers") == "1" || c.Query("include_peers") == "true"
	task, err := cat.GetTorrent(c.Request.Context(), instanceID, vfsplugin.DownloaderGetRequest{
		InfoHash:        hash,
		IncludeFiles:    includeFiles,
		IncludeTrackers: includeTrackers,
		IncludePeers:    includePeers,
	})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if task == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "未找到对应的种子任务"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"task": task})
}

func submitDownloaderTaskHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req struct {
		Kind          string   `json:"kind"` // "torrent" | "magnet"
		PayloadB64    string   `json:"payload_b64"`
		Magnet        string   `json:"magnet"`
		Magnets       []string `json:"magnets"`
		SavePath      string   `json:"save_path"`
		Category      string   `json:"category"`
		Tags          []string `json:"tags"`
		Paused        bool     `json:"paused"`
		ContentLayout string   `json:"content_layout"`
		AutoTMM       *bool    `json:"auto_tmm"`
		UploadLimit   int64    `json:"upload_limit"`
		DownloadLimit int64    `json:"download_limit"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}

	// Support batch magnet/URL lines in a single dialog submission.
	if len(req.Magnets) > 0 && strings.TrimSpace(req.PayloadB64) == "" {
		results := make([]*vfsplugin.DownloaderSubmitResponse, 0, len(req.Magnets))
		var errs []string
		for _, raw := range req.Magnets {
			m := strings.TrimSpace(raw)
			if m == "" {
				continue
			}
			res, err := cat.Submit(c.Request.Context(), instanceID, vfsplugin.DownloaderSubmitRequest{
				Kind:          "magnet",
				Magnet:        m,
				SavePath:      req.SavePath,
				Category:      req.Category,
				Tags:          req.Tags,
				Paused:        req.Paused,
				ContentLayout: req.ContentLayout,
				AutoTMM:       req.AutoTMM,
				UploadLimit:   req.UploadLimit,
				DownloadLimit: req.DownloadLimit,
			})
			if err != nil {
				errs = append(errs, err.Error())
				continue
			}
			results = append(results, res)
		}
		if len(results) == 0 && len(errs) > 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": errs[0], "errors": errs})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true, "submitted": len(results), "results": results, "errors": errs})
		return
	}

	res, err := cat.Submit(c.Request.Context(), instanceID, vfsplugin.DownloaderSubmitRequest{
		Kind:          req.Kind,
		PayloadB64:    req.PayloadB64,
		Magnet:        req.Magnet,
		SavePath:      req.SavePath,
		Category:      req.Category,
		Tags:          req.Tags,
		Paused:        req.Paused,
		ContentLayout: req.ContentLayout,
		AutoTMM:       req.AutoTMM,
		UploadLimit:   req.UploadLimit,
		DownloadLimit: req.DownloadLimit,
	})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "submitted": 1, "result": res})
}

func pauseDownloaderTasksHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req struct {
		InfoHash string   `json:"info_hash"`
		Hashes   []string `json:"hashes"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	hashes := normalizeRequestHashes(req.InfoHash, req.Hashes)
	if len(hashes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少选择一个种子任务"})
		return
	}
	if err := cat.PauseTasks(c.Request.Context(), instanceID, hashes); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "count": len(hashes)})
}

func resumeDownloaderTasksHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req struct {
		InfoHash string   `json:"info_hash"`
		Hashes   []string `json:"hashes"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	hashes := normalizeRequestHashes(req.InfoHash, req.Hashes)
	if len(hashes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少选择一个种子任务"})
		return
	}
	if err := cat.ResumeTasks(c.Request.Context(), instanceID, hashes); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "count": len(hashes)})
}

func recheckDownloaderTasksHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req struct {
		InfoHash string   `json:"info_hash"`
		Hashes   []string `json:"hashes"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	hashes := normalizeRequestHashes(req.InfoHash, req.Hashes)
	if len(hashes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少选择一个种子任务"})
		return
	}
	for _, h := range hashes {
		if err := cat.Recheck(c.Request.Context(), instanceID, h); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "count": len(hashes)})
}

func reannounceDownloaderTasksHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req struct {
		InfoHash string   `json:"info_hash"`
		Hashes   []string `json:"hashes"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	hashes := normalizeRequestHashes(req.InfoHash, req.Hashes)
	if len(hashes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少选择一个种子任务"})
		return
	}
	if err := cat.ReannounceTasks(c.Request.Context(), instanceID, hashes); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "count": len(hashes)})
}

func moveDownloaderTasksHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req struct {
		InfoHash string   `json:"info_hash"`
		Hashes   []string `json:"hashes"`
		SavePath string   `json:"save_path"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	savePath := strings.TrimSpace(req.SavePath)
	if savePath == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "目标保存路径不能为空"})
		return
	}
	hashes := normalizeRequestHashes(req.InfoHash, req.Hashes)
	if len(hashes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少选择一个种子任务"})
		return
	}
	for _, h := range hashes {
		if err := cat.SetLocation(c.Request.Context(), instanceID, h, savePath); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "count": len(hashes)})
}

func deleteDownloaderTasksHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req struct {
		InfoHash    string   `json:"info_hash"`
		Hashes      []string `json:"hashes"`
		DeleteFiles bool     `json:"delete_files"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	hashes := normalizeRequestHashes(req.InfoHash, req.Hashes)
	if len(hashes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少选择一个种子任务"})
		return
	}
	res, err := cat.DeleteTasks(c.Request.Context(), instanceID, vfsplugin.DownloaderDeleteRequest{
		Hashes:      hashes,
		DeleteFiles: req.DeleteFiles,
	})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "deleted": res.Deleted})
}

func selectDownloaderFilesHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req vfsplugin.DownloaderSelectFilesRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	req.InfoHash = strings.ToLower(strings.TrimSpace(req.InfoHash))
	if req.InfoHash == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "种子 info_hash 不能为空"})
		return
	}
	res, err := cat.SetFileSelection(c.Request.Context(), instanceID, req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, res)
}

func setDownloaderCategoryHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req struct {
		InfoHash string   `json:"info_hash"`
		Hashes   []string `json:"hashes"`
		Category string   `json:"category"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	hashes := normalizeRequestHashes(req.InfoHash, req.Hashes)
	if len(hashes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少选择一个种子任务"})
		return
	}
	if err := cat.SetCategory(c.Request.Context(), instanceID, vfsplugin.DownloaderSetCategoryRequest{
		Hashes:   hashes,
		Category: strings.TrimSpace(req.Category),
	}); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "count": len(hashes)})
}

func updateDownloaderTagsHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req struct {
		InfoHash string   `json:"info_hash"`
		Hashes   []string `json:"hashes"`
		Tags     []string `json:"tags"`
		Mode     string   `json:"mode"` // "add" | "remove" | "set"
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	hashes := normalizeRequestHashes(req.InfoHash, req.Hashes)
	if len(hashes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少选择一个种子任务"})
		return
	}
	if err := cat.UpdateTags(c.Request.Context(), instanceID, vfsplugin.DownloaderTagsRequest{
		Hashes: hashes,
		Tags:   req.Tags,
		Mode:   req.Mode,
	}); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "count": len(hashes)})
}

func setDownloaderTaskLimitsHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req struct {
		InfoHash    string   `json:"info_hash"`
		Hashes      []string `json:"hashes"`
		DownloadBPS *int64   `json:"download_bps"`
		UploadBPS   *int64   `json:"upload_bps"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	hashes := normalizeRequestHashes(req.InfoHash, req.Hashes)
	if len(hashes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少选择一个种子任务"})
		return
	}
	if err := cat.SetTaskLimits(c.Request.Context(), instanceID, vfsplugin.DownloaderTaskLimitsRequest{
		Hashes:      hashes,
		DownloadBPS: req.DownloadBPS,
		UploadBPS:   req.UploadBPS,
	}); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "count": len(hashes)})
}

func getDownloaderLimitsHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	limits, err := cat.GetLimits(c.Request.Context(), instanceID)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, limits)
}

func setDownloaderLimitsHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req vfsplugin.DownloaderLimits
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	limits, err := cat.SetLimits(c.Request.Context(), instanceID, req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, limits)
}

func setDownloaderTaskOptionsHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req struct {
		InfoHash           string   `json:"info_hash"`
		Hashes             []string `json:"hashes"`
		ForceStart         *bool    `json:"force_start"`
		SequentialDownload *bool    `json:"sequential_download"`
		FirstLastPiecePrio *bool    `json:"first_last_piece_prio"`
		SuperSeeding       *bool    `json:"super_seeding"`
		AutoTMM            *bool    `json:"auto_tmm"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	hashes := normalizeRequestHashes(req.InfoHash, req.Hashes)
	if len(hashes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少选择一个种子任务"})
		return
	}
	if err := cat.SetTaskOptions(c.Request.Context(), instanceID, vfsplugin.DownloaderTaskOptionsRequest{
		Hashes:             hashes,
		ForceStart:         req.ForceStart,
		SequentialDownload: req.SequentialDownload,
		FirstLastPiecePrio: req.FirstLastPiecePrio,
		SuperSeeding:       req.SuperSeeding,
		AutoTMM:            req.AutoTMM,
	}); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "count": len(hashes)})
}

func setDownloaderQueuePositionHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req struct {
		InfoHash string   `json:"info_hash"`
		Hashes   []string `json:"hashes"`
		Action   string   `json:"action"` // "top" | "up" | "down" | "bottom"
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	hashes := normalizeRequestHashes(req.InfoHash, req.Hashes)
	if len(hashes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少选择一个种子任务"})
		return
	}
	if err := cat.SetQueuePosition(c.Request.Context(), instanceID, vfsplugin.DownloaderQueueRequest{
		Hashes: hashes,
		Action: strings.TrimSpace(req.Action),
	}); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "count": len(hashes)})
}

func setDownloaderShareLimitsHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req struct {
		InfoHash            string   `json:"info_hash"`
		Hashes              []string `json:"hashes"`
		RatioLimit          *float64 `json:"ratio_limit"`
		SeedingTimeLimitMin *int64   `json:"seeding_time_limit_min"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	hashes := normalizeRequestHashes(req.InfoHash, req.Hashes)
	if len(hashes) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请至少选择一个种子任务"})
		return
	}
	if err := cat.SetShareLimits(c.Request.Context(), instanceID, vfsplugin.DownloaderShareLimitsRequest{
		Hashes:              hashes,
		RatioLimit:          req.RatioLimit,
		SeedingTimeLimitMin: req.SeedingTimeLimitMin,
	}); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "count": len(hashes)})
}

func manageDownloaderTrackersHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req vfsplugin.DownloaderTrackersRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	req.InfoHash = strings.ToLower(strings.TrimSpace(req.InfoHash))
	if req.InfoHash == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "种子 info_hash 不能为空"})
		return
	}
	if err := cat.ManageTrackers(c.Request.Context(), instanceID, req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func replaceDownloaderTrackersHandler(c *gin.Context) {
	cat, instanceID, ok := loadDownloaderCatalogForRequest(c)
	if !ok {
		return
	}
	var req vfsplugin.DownloaderReplaceTrackerRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求参数解析失败: " + err.Error()})
		return
	}
	req.Find = strings.TrimSpace(req.Find)
	if req.Find == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "待替换关键字不能为空"})
		return
	}
	res, err := cat.ReplaceTrackers(c.Request.Context(), instanceID, req)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, res)
}
