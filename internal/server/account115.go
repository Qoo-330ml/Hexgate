package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/pluginhost"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type folderBrowserDriver interface {
	LoginCheck() error
	ListFiles(ctx context.Context, dirID string) ([]vfs.File, error)
	GetFileByPath(ctx context.Context, path string) (*vfs.File, error)
}

type freshFolderBrowserDriver interface {
	GetFileByPathFresh(ctx context.Context, path string) (*vfs.File, error)
}

type folderItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
}

func qrcode115Token(c *gin.Context) {
	client, err := pluginhost.Default().EnsureClient(c.Request.Context(), "115")
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": err.Error()})
		return
	}
	resp, err := client.StartAuthFlow(c.Request.Context(), "cookie_qrcode", map[string]any{"auto_complete": false})
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"state": true,
		"data": gin.H{
			"sign": resp.Result["sign"],
			"time": resp.Result["time"],
			"uid":  resp.Result["uid"],
		},
	})
}

func qrcode115Status(c *gin.Context) {
	sign := c.Query("sign")
	timeStr := c.Query("time")
	uid := c.Query("uid")

	if sign == "" || timeStr == "" || uid == "" {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": "缺少参数"})
		return
	}

	timeVal, err := strconv.ParseInt(timeStr, 10, 64)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": "time 参数格式错误"})
		return
	}

	client, err := pluginhost.Default().EnsureClient(c.Request.Context(), "115")
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": err.Error()})
		return
	}
	resp, err := client.ExecutePluginAction(c.Request.Context(), "cookie_qrcode_status", map[string]any{
		"uid":  uid,
		"sign": sign,
		"time": timeVal,
	})
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"state": true,
		"data": gin.H{
			"status": resp.Data["status"],
		},
	})
}

func qrcode115Result(c *gin.Context) {
	var req struct {
		App         string `json:"app"`
		UID         string `json:"uid"`
		DisplayName string `json:"display_name"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": "请求格式错误"})
		return
	}

	if req.UID == "" {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": "缺少 uid"})
		return
	}

	client, err := pluginhost.Default().EnsureClient(c.Request.Context(), "115")
	if err != nil {
		hexlog.New("error", "115", "115.qr_login_failed").
			Narrative("115 Cookie 扫码登录失败（无法连接 115 插件）").
			Group("登录", hexlog.F("客户端", firstNonEmpty(req.App, "默认")), hexlog.F("阶段", "连接 115 插件")).
			Error(err).
			Emit(store)
		c.JSON(http.StatusOK, gin.H{"state": false, "error": err.Error()})
		return
	}
	resp, err := client.ExecutePluginAction(c.Request.Context(), "cookie_qrcode_result", map[string]any{
		"app":          req.App,
		"uid":          req.UID,
		"display_name": req.DisplayName,
	})
	if err != nil {
		hexlog.New("error", "115", "115.qr_login_failed").
			Narrative("115 Cookie 扫码登录失败（获取登录凭证出错）").
			Group("登录", hexlog.F("客户端", firstNonEmpty(req.App, "默认")), hexlog.F("阶段", "获取登录凭证")).
			Error(err).
			Emit(store)
		c.JSON(http.StatusOK, gin.H{"state": false, "error": err.Error()})
		return
	}

	accountLabel := firstNonEmpty(fmt.Sprint(resp.Data["account_name"]), fmt.Sprint(resp.Data["user_name"]), req.DisplayName)
	if accountLabel == "<nil>" {
		accountLabel = ""
	}
	if accountLabel != "" {
		hexlog.New("success", "115", "115.qr_login_ok").
			Narrative("115 账号「%s」已通过扫码完成 Cookie 登录", accountLabel).
			Group("登录", hexlog.F("账号", accountLabel), hexlog.F("客户端", firstNonEmpty(req.App, "默认"))).
			Emit(store)
	} else {
		hexlog.New("success", "115", "115.qr_login_ok").
			Narrative("已通过扫码完成 115 Cookie 登录（客户端：%s）", firstNonEmpty(req.App, "默认")).
			Group("登录", hexlog.F("客户端", firstNonEmpty(req.App, "默认"))).
			Emit(store)
	}
	c.JSON(http.StatusOK, gin.H{
		"state": true,
		"data": gin.H{
			"cookie":       resp.Data["cookie"],
			"user_name":    resp.Data["user_name"],
			"account_name": resp.Data["account_name"],
		},
	})
}

func signIn115(c *gin.Context) {
	var req struct {
		CookieType string `json:"cookie_type"`
	}
	if c.Request.Body != nil && c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "error": "请求格式错误"})
			return
		}
	}

	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "error": "加载配置失败"})
		return
	}

	var activeCookies []gcfg.CookieEntry
	switch req.CookieType {
	case "main_cookies":
		activeCookies = cfg.ActiveCookies()
	case "guest_cookies":
		activeCookies = cfg.ActiveGuestCookies()
	default:
		activeCookies = cfg.ActiveAllCookies()
	}
	activeCookies = unique115SignInCookiesByUserID(activeCookies)
	if len(activeCookies) == 0 {
		c.JSON(http.StatusOK, gin.H{"success": false, "error": "没有可用的 Cookie"})
		return
	}

	var results []signInResult
	allSuccess := true

	for _, cookieEntry := range activeCookies {
		d, err := dualdriver.NewCookie115DualDriver(cookieEntry.Name, cookieEntry.Cookie, cfg.Cookies.QPS, "")
		if err != nil {
			hexlog.New("warn", "115", "115.signin_failed").
				Narrative("115 账号「%s」手动签到失败（初始化驱动出错）", cookieEntry.Name).
				Group("账号", hexlog.F("名称", cookieEntry.Name), hexlog.F("方式", "手动签到")).
				Error(err).
				Emit(store)
			results = append(results, signInResult{Name: cookieEntry.Name, Success: false, Error: err.Error()})
			allSuccess = false
			continue
		}

		result, err := d.SignIn(context.Background())
		if err != nil {
			hexlog.New("warn", "115", "115.signin_failed").
				Narrative("115 账号「%s」手动签到失败（签到接口请求异常）", cookieEntry.Name).
				Group("账号", hexlog.F("名称", cookieEntry.Name), hexlog.F("方式", "手动签到")).
				Error(err).
				Emit(store)
			results = append(results, signInResult{Name: cookieEntry.Name, Success: false, Error: err.Error()})
			allSuccess = false
			continue
		}

		if !result.Success {
			hexlog.New("warn", "115", "115.signin_failed").
				Narrative("115 账号「%s」手动签到未成功：%s", cookieEntry.Name, result.Msg).
				Group("账号", hexlog.F("名称", cookieEntry.Name), hexlog.F("返回信息", result.Msg)).
				Emit(store)
			results = append(results, signInResult{Name: cookieEntry.Name, Success: false, Error: result.Msg})
			allSuccess = false
			continue
		}

		hexlog.New("success", "115", "115.signin_ok").
			Narrative("115 账号「%s」手动签到成功：%s", cookieEntry.Name, result.Msg).
			Group("账号", hexlog.F("名称", cookieEntry.Name), hexlog.F("签到回执", result.Msg)).
			Emit(store)
		results = append(results, signInResult{
			Name:    cookieEntry.Name,
			Success: result.Success,
			Points:  result.Points,
			Msg:     result.Msg,
		})
	}

	if len(results) == 1 {
		r := results[0]
		if !r.Success {
			c.JSON(http.StatusOK, gin.H{"success": false, "error": r.Error})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"success": r.Success,
			"points":  r.Points,
			"msg":     r.Msg,
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success":      allSuccess,
		"results":      results,
		"total_points": totalPoints(results),
		"msg":          fmt.Sprintf("签到完成: %d/%d 成功", countSuccess(results), len(results)),
	})
}

func cookie115AccountInfo(c *gin.Context) {
	var req struct {
		AccountName string `json:"account_name"`
		Cookie      string `json:"cookie"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	if strings.TrimSpace(req.Cookie) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 Cookie"})
		return
	}

	cfg, err := gcfg.Load(configPath)
	clientID := ""
	if err == nil && cfg != nil {
		clientID = cfg.Open115.ClientID
	}
	if clientID == "" {
		clientID = "100195125"
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 30*time.Second)
	defer cancel()

	client, err := pluginhost.Default().EnsureClient(ctx, "115")
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"error": err.Error()})
		return
	}
	resp, err := client.ExecutePluginAction(ctx, "cookie_account_info", map[string]any{
		"account_name": req.AccountName,
		"cookie":       req.Cookie,
		"client_id":    clientID,
	})
	if err != nil {
		hexlog.New("warn", "115", "115.account_info_failed").
			Narrative("查询 115 Cookie 账号「%s」信息失败", firstNonEmpty(req.AccountName, "未命名")).
			Group("账号", hexlog.F("名称", firstNonEmpty(req.AccountName, "未命名"))).
			Error(err).
			Emit(store)
		c.JSON(http.StatusOK, gin.H{"error": err.Error()})
		return
	}

	hexlog.New("success", "115", "115.account_info_ok").
		Narrative("已验证 115 Cookie 账号「%s」（网盘昵称：%v）", firstNonEmpty(req.AccountName, "未命名"), resp.Data["user_name"]).
		Group("账号", hexlog.F("名称", firstNonEmpty(req.AccountName, "未命名")), hexlog.F("昵称", fmt.Sprintf("%v", resp.Data["user_name"]))).
		Emit(store)
	c.JSON(http.StatusOK, resp.Data)
}

func list115Folders(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载配置失败"})
		return
	}

	requested := strings.TrimSpace(c.Query("driver_name"))
	if requested != "" {
		if storage := cfg.FindStoragePluginByName(requested); storage != nil && strings.EqualFold(strings.TrimSpace(storage.Name), requested) {
			listStorageFolders(c)
			return
		}
	}

	driverRef := findFolderBrowserDriverRef(cfg, requested)
	if driverRef == nil {
		if requested == "" && cfg.FirstActiveStoragePlugin() != nil {
			listStorageFolders(c)
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "没有可用的 115 驱动"})
		return
	}

	drv, driverName, driverType := newFolderBrowserDriver(cfg, driverRef)
	if drv == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "没有可用的 115 驱动"})
		return
	}

	path := strings.Trim(strings.TrimSpace(c.Query("path")), "/")
	refresh := c.Query("refresh") == "1" || strings.EqualFold(c.Query("refresh"), "true")

	if !refresh {
		if folders, ok := loadFolderBrowserCache(driverName, path); ok {
			c.JSON(http.StatusOK, gin.H{
				"path":        path,
				"id":          cachedDirID(driverName, path),
				"driver_name": driverName,
				"driver_type": driverType,
				"folders":     folders,
				"cached":      true,
			})
			return
		}
	}

	if err := drv.LoginCheck(); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("115 登录失败 [%s]: %v", driverName, err)})
		return
	}

	ctx := c.Request.Context()
	current, err := resolveFolderForBrowser(ctx, drv, driverName, path, true)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("目录不存在: %v", err)})
		return
	}
	if current == nil || !current.IsDir() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "当前路径不是文件夹"})
		return
	}

	files, err := drv.ListFiles(ctx, current.ID)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": fmt.Sprintf("读取目录失败: %v", err)})
		return
	}

	folders := make([]folderItem, 0)
	cacheFolders := make([]database.RemoteFolderCache, 0)
	for _, f := range files {
		if !f.IsDir() {
			continue
		}
		childPath := f.Name
		if path != "" {
			childPath = path + "/" + f.Name
		}
		folders = append(folders, folderItem{
			ID:   f.ID,
			Name: f.Name,
			Path: childPath,
		})
		cacheFolders = append(cacheFolders, database.RemoteFolderCache{
			DriverName: driverName,
			DriverType: driverType,
			ParentPath: path,
			Path:       childPath,
			FolderID:   f.ID,
			Name:       f.Name,
		})
	}
	sort.Slice(folders, func(i, j int) bool {
		return strings.ToLower(folders[i].Name) < strings.ToLower(folders[j].Name)
	})

	saveFolderBrowserCache(database.RemoteDirCache{
		DriverName: driverName,
		DriverType: driverType,
		Path:       path,
		FolderID:   current.ID,
	}, cacheFolders)

	c.JSON(http.StatusOK, gin.H{
		"path":        path,
		"id":          current.ID,
		"driver_name": driverName,
		"driver_type": driverType,
		"folders":     folders,
		"cached":      false,
	})
}

func loadFolderBrowserCache(driverName, path string) ([]folderItem, bool) {
	if store == nil || store.DB == nil || store.RemoteFolders == nil {
		return nil, false
	}
	if _, err := store.RemoteFolders.GetLoadedDir(store.DB, driverName, path); err != nil {
		return nil, false
	}
	cachedFolders, err := store.RemoteFolders.ListChildren(store.DB, driverName, path)
	if err != nil {
		return nil, false
	}
	if len(cachedFolders) == 0 {
		return nil, false
	}
	folders := make([]folderItem, 0, len(cachedFolders))
	for _, f := range cachedFolders {
		folders = append(folders, folderItem{
			ID:   f.FolderID,
			Name: f.Name,
			Path: f.Path,
		})
	}
	return folders, true
}

func cachedDirID(driverName, path string) string {
	if path == "" {
		return "0"
	}
	if store == nil || store.DB == nil || store.RemoteFolders == nil {
		return ""
	}
	if dir, err := store.RemoteFolders.GetLoadedDir(store.DB, driverName, path); err == nil {
		return dir.FolderID
	}
	if folder, err := store.RemoteFolders.GetFolderByPath(store.DB, driverName, path); err == nil {
		return folder.FolderID
	}
	return ""
}

func resolveFolderForBrowser(ctx context.Context, drv folderBrowserDriver, driverName, path string, fresh bool) (*vfs.File, error) {
	if path == "" {
		return &vfs.File{ID: "0", IsDirFlag: 1, Name: "/"}, nil
	}
	if !fresh && store != nil && store.DB != nil && store.RemoteFolders != nil {
		if dir, err := store.RemoteFolders.GetLoadedDir(store.DB, driverName, path); err == nil && dir.FolderID != "" {
			return &vfs.File{ID: dir.FolderID, IsDirFlag: 1, Name: pathBase(path)}, nil
		}
		if folder, err := store.RemoteFolders.GetFolderByPath(store.DB, driverName, path); err == nil && folder.FolderID != "" {
			return &vfs.File{ID: folder.FolderID, IsDirFlag: 1, Name: folder.Name}, nil
		}
	}
	if freshDrv, ok := drv.(freshFolderBrowserDriver); ok {
		return freshDrv.GetFileByPathFresh(ctx, path)
	}
	return drv.GetFileByPath(ctx, path)
}

func saveFolderBrowserCache(dir database.RemoteDirCache, folders []database.RemoteFolderCache) {
	if store == nil || store.DB == nil || store.RemoteFolders == nil {
		return
	}
	if err := store.RemoteFolders.ReplaceChildren(store.DB, dir, folders); err != nil {
		hexlog.New("warn", "115", "115.dir_cache_failed").
			Narrative("写入 115 目录「%s」本地缓存失败", firstNonEmpty(dir.Path, "/")).
			Group("缓存", hexlog.F("驱动", firstNonEmpty(dir.DriverName, "默认")), hexlog.Mono("路径", firstNonEmpty(dir.Path, "/"))).
			Error(err).
			Emit(store)
	}
}

func pathBase(path string) string {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 {
		return "/"
	}
	return parts[len(parts)-1]
}

func findFolderBrowserDriverRef(cfg *gcfg.Config, name string) *gcfg.DualDriverRef {
	if name != "" {
		for i := range cfg.Cookies.MainCookies {
			entry := &cfg.Cookies.MainCookies[i]
			if entry.Name == name && entry.Enabled && entry.Cookie != "" {
				return &gcfg.DualDriverRef{
					Name:   entry.Name,
					Cookie: &gcfg.CookieRef{Name: entry.Name, Cookie: entry.Cookie},
				}
			}
		}
		return nil
	}

	entry, idx := cfg.NextActiveCookieWithIndex("folder_browser")
	if entry == nil {
		return nil
	}
	displayName := strings.TrimSpace(entry.Name)
	if displayName == "" {
		displayName = fmt.Sprintf("cookie#%d", idx+1)
	}
	return &gcfg.DualDriverRef{
		Name:   displayName,
		Cookie: &gcfg.CookieRef{Name: displayName, Cookie: entry.Cookie},
	}
}

func newFolderBrowserDriver(cfg *gcfg.Config, driverRef *gcfg.DualDriverRef) (folderBrowserDriver, string, string) {
	if driverRef != nil && driverRef.Cookie != nil {
		var qps float64
		if cfg != nil {
			qps = cfg.Cookies.QPS
		}
		dd, err := dualdriver.NewCookie115DualDriver(driverRef.Cookie.Name, driverRef.Cookie.Cookie, qps, "")
		if err != nil {
			return nil, "", ""
		}
		return dd, driverRef.Cookie.Name, "cookie"
	}
	return nil, "", ""
}

func countSuccess(results []signInResult) int {
	n := 0
	for _, r := range results {
		if r.Success {
			n++
		}
	}
	return n
}

func totalPoints(results []signInResult) int {
	n := 0
	for _, r := range results {
		if r.Success {
			n += r.Points
		}
	}
	return n
}

func unique115SignInCookiesByUserID(entries []gcfg.CookieEntry) []gcfg.CookieEntry {
	seen := map[string]bool{}
	out := entries[:0]
	for _, entry := range entries {
		userID := cookie115UserID(entry.Cookie)
		if userID != "" {
			if seen[userID] {
				continue
			}
			seen[userID] = true
		}
		out = append(out, entry)
	}
	return out
}

type signInResult struct {
	Name    string `json:"name"`
	Success bool   `json:"success"`
	Points  int    `json:"points"`
	Msg     string `json:"msg"`
	Error   string `json:"error,omitempty"`
}

func cookie115UserID(cookieHeader string) string {
	req := &http.Request{Header: http.Header{"Cookie": {cookieHeader}}}
	for _, cookie := range req.Cookies() {
		if strings.EqualFold(cookie.Name, "UID") {
			return normalize115UserID(cookie.Value)
		}
	}
	return ""
}

func normalize115UserID(value string) string {
	return strings.SplitN(strings.TrimSpace(value), "_", 2)[0]
}
