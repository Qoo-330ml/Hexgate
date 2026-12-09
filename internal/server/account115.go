package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/driver115"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
	"github.com/Qoo-330ml/Hexgate/internal/driver115open"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

type folderBrowserDriver interface {
	LoginCheck() error
	ListFiles(ctx context.Context, dirID string) ([]models.File, error)
	GetFileByPath(ctx context.Context, path string) (*models.File, error)
}

type freshFolderBrowserDriver interface {
	GetFileByPathFresh(ctx context.Context, path string) (*models.File, error)
}

type folderItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Path string `json:"path"`
}

func qrcode115Token(c *gin.Context) {
	session, err := sdkdriver.Default().QRCodeStart()
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"state": false,
			"error": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"state": true,
		"data": gin.H{
			"sign": session.Sign,
			"time": session.Time,
			"uid":  session.UID,
		},
	})
}

func qrcode115Status(c *gin.Context) {
	sign := c.Query("sign")
	timeStr := c.Query("time")
	uid := c.Query("uid")

	if sign == "" || timeStr == "" || uid == "" {
		c.JSON(http.StatusOK, gin.H{
			"state": false,
			"error": "缺少参数",
		})
		return
	}

	timeVal, err := strconv.ParseInt(timeStr, 10, 64)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"state": false,
			"error": "time 参数格式错误",
		})
		return
	}

	session := &sdkdriver.QRCodeSession{
		Sign: sign,
		Time: timeVal,
		UID:  uid,
	}

	status, err := sdkdriver.Default().QRCodeStatus(session)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"state": false,
			"error": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"state": true,
		"data": gin.H{
			"status": status.Status,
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
		c.JSON(http.StatusOK, gin.H{
			"state": false,
			"error": "请求格式错误",
		})
		return
	}

	if req.UID == "" {
		c.JSON(http.StatusOK, gin.H{
			"state": false,
			"error": "缺少 uid",
		})
		return
	}

	app := sdkdriver.LoginApp(req.App)
	if app == "" {
		app = sdkdriver.LoginAppWeb
	}

	session := &sdkdriver.QRCodeSession{
		UID: req.UID,
	}

	credential, err := sdkdriver.Default().QRCodeLoginWithApp(session, app)
	if err != nil {
		store.LogSystem("error", "115", fmt.Sprintf("扫码登录失败: %v", err))
		c.JSON(http.StatusOK, gin.H{
			"state": false,
			"error": err.Error(),
		})
		return
	}

	store.LogSystem("success", "115", fmt.Sprintf("扫码登录成功 (app=%s)", req.App))

	cookie := fmt.Sprintf("UID=%s; CID=%s; SEID=%s; KID=%s", credential.UID, credential.CID, credential.SEID, credential.KID)
	accountName := strings.TrimSpace(req.DisplayName)
	d := &driver115.Driver115{}
	payload, _ := json.Marshal(map[string]string{"cookie": cookie})
	if err := d.FromJSON(payload); err == nil {
		if err := d.LoginCheck(); err == nil && strings.TrimSpace(d.GetUserName()) != "" {
			accountName = d.GetUserName()
		} else if err != nil {
			store.LogSystem("warn", "115", fmt.Sprintf("扫码登录后获取账号名失败: %v", err))
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"state": true,
		"data": gin.H{
			"cookie":       gin.H{"UID": credential.UID, "CID": credential.CID, "SEID": credential.SEID, "KID": credential.KID},
			"user_name":    accountName,
			"account_name": accountName,
		},
	})
}

func signIn115(c *gin.Context) {
	var req struct {
		CookieType string `json:"cookie_type"`
	}
	if c.Request.Body != nil && c.Request.ContentLength != 0 {
		_ = c.ShouldBindJSON(&req)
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
		d := &driver115.Driver115{}
		d.SetAccountName(cookieEntry.Name)
		d.InitClients(cookieEntry.Cookie)

		result, err := d.SignIn(context.Background())
		if err != nil {
			store.LogSystem("warn", "115", fmt.Sprintf("签到失败 [%s]: %v", cookieEntry.Name, err))
			results = append(results, signInResult{
				Name:    cookieEntry.Name,
				Success: false,
				Error:   err.Error(),
			})
			allSuccess = false
			continue
		}

		if !result.Success {
			store.LogSystem("warn", "115", fmt.Sprintf("签到失败 [%s]: %s", cookieEntry.Name, result.Msg))
			results = append(results, signInResult{
				Name:    cookieEntry.Name,
				Success: false,
				Error:   result.Msg,
			})
			allSuccess = false
			continue
		}

		store.LogSystem("success", "115", fmt.Sprintf("签到成功 [%s]: %s", cookieEntry.Name, result.Msg))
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

	d := driver115open.NewDriver115Open(clientID, "", "")
	d.SetAccountName(req.AccountName)
	if _, err := d.LoginWithCookie(ctx, req.Cookie); err != nil {
		store.LogSystem("warn", "115", fmt.Sprintf("Cookie 换取账号信息 token 失败 [%s]: %v", req.AccountName, err))
		c.JSON(http.StatusOK, gin.H{"error": err.Error()})
		return
	}

	info, err := d.GetAccountInfo(ctx)
	if err != nil {
		store.LogSystem("warn", "115", fmt.Sprintf("获取 Cookie 账号信息失败 [%s]: %v", req.AccountName, err))
		c.JSON(http.StatusOK, gin.H{"error": err.Error()})
		return
	}

	store.LogSystem("success", "115", fmt.Sprintf("获取 Cookie 账号信息成功: %s", info.UserName))

	c.JSON(http.StatusOK, gin.H{
		"user_name":         info.UserName,
		"face":              info.Face,
		"level_name":        info.LevelName,
		"expire":            info.Expire,
		"total_size":        info.TotalSize,
		"used_size":         info.UsedSize,
		"expires_in":        d.GetExpiresIn(),
		"token_obtained_at": time.Now().Unix(),
	})
}

func list115Folders(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "加载配置失败"})
		return
	}

	requested := strings.TrimSpace(c.Query("driver_name"))
	if requested != "" {
		if storage := cfg.FindStorageByName(requested); storage != nil && strings.EqualFold(strings.TrimSpace(storage.Name), requested) {
			listStorageFolders(c)
			return
		}
	}

	driverRef := findFolderBrowserDriverRef(cfg, requested)
	if driverRef == nil {
		if requested == "" && cfg.FindStorageByName("") != nil {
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

func resolveFolderForBrowser(ctx context.Context, drv folderBrowserDriver, driverName, path string, fresh bool) (*models.File, error) {
	if path == "" {
		return &models.File{ID: "0", IsDirFlag: 1, Name: "/"}, nil
	}
	if !fresh && store != nil && store.DB != nil && store.RemoteFolders != nil {
		if dir, err := store.RemoteFolders.GetLoadedDir(store.DB, driverName, path); err == nil && dir.FolderID != "" {
			return &models.File{ID: dir.FolderID, IsDirFlag: 1, Name: pathBase(path)}, nil
		}
		if folder, err := store.RemoteFolders.GetFolderByPath(store.DB, driverName, path); err == nil && folder.FolderID != "" {
			return &models.File{ID: folder.FolderID, IsDirFlag: 1, Name: folder.Name}, nil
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
		store.LogSystem("warn", "115", fmt.Sprintf("保存目录缓存失败: %v", err))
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
	_ = cfg
	if driverRef.Cookie != nil {
		d := &driver115.Driver115{}
		d.SetAccountName(driverRef.Cookie.Name)
		d.FromJSON([]byte(`{"cookie":"` + driverRef.Cookie.Cookie + `"}`))
		return d, driverRef.Cookie.Name, "cookie"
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
