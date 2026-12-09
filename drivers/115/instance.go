package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115"
	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/models"
	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115open"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type instance115 struct {
	cfg     vfsplugin.InstanceConfig
	driver  *p115.Driver115
	plugin  *Plugin115
	role    string
	isGuest bool
}

func newInstance115(plugin *Plugin115, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	if strings.EqualFold(extraString(cfg.Extra, "auth_mode"), "open115") ||
		(extractCookie(cfg) == "" && extraString(cfg.Extra, "refresh_token") != "") {
		return newInstance115Open(cfg)
	}
	cookie := extractCookie(cfg)
	if cookie == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "115 instance %q missing cookie credential", cfg.Name)
	}
	drv := &p115.Driver115{}
	drv.SetAccountName(strings.TrimSpace(cfg.Name))
	if proxy := strings.TrimSpace(extraString(cfg.Extra, "proxy")); proxy != "" {
		drv.SetProxy(proxy)
	}
	if budget := extraInt(cfg.Extra, "daily_budget"); budget > 0 {
		p115.SetAccountDailyBudget(cfg.Name, budget)
	}
	raw, _ := json.Marshal(map[string]string{"cookie": cookie})
	if err := drv.FromJSON(raw); err != nil {
		return nil, map115Error("parse 115 cookie", err)
	}
	inst := &instance115{
		cfg:    cfg,
		driver: drv,
		plugin: plugin,
		role:   extractRole(cfg),
	}
	return instance115Uploader{instance115: inst}, nil
}

func extractCookie(cfg vfsplugin.InstanceConfig) string {
	if tok := strings.TrimSpace(cfg.Token); tok != "" {
		return tok
	}
	if c := strings.TrimSpace(extraString(cfg.Extra, "cookie")); c != "" {
		return c
	}
	return ""
}

func extractRole(cfg vfsplugin.InstanceConfig) string {
	role := strings.ToLower(strings.TrimSpace(extraString(cfg.Extra, "role")))
	if role == "" {
		role = "main"
	}
	return role
}

func extraString(extra map[string]any, key string) string {
	if extra == nil {
		return ""
	}
	v, ok := extra[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func extraBool(extra map[string]any, key string) bool {
	if extra == nil {
		return false
	}
	b, _ := extra[key].(bool)
	return b
}

func extraInt(extra map[string]any, key string) int {
	if extra == nil {
		return 0
	}
	switch v := extra[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	default:
		return 0
	}
}

func (i *instance115) Kind() vfsplugin.Kind { return vfsplugin.Kind115 }
func (i *instance115) AccountName() string  { return strings.TrimSpace(i.cfg.Name) }

func (i *instance115) LoginCheck(_ context.Context) error {
	if i.driver == nil {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "115 driver uninitialized")
	}
	if err := i.driver.LoginCheck(); err != nil {
		return map115Error("115 login check", err)
	}
	return nil
}

func (i *instance115) List(ctx context.Context, dirRef string) ([]vfsplugin.Entry, error) {
	dirID := strings.TrimSpace(dirRef)
	if dirID == "" || dirID == "/" {
		dirID = "0"
	}
	if strings.HasPrefix(dirID, "/") {
		f, err := i.driver.GetFileByPath(ctx, dirID)
		if err != nil {
			return nil, map115Error("stat dir for list", err)
		}
		dirID = f.ID
	}
	files, err := i.driver.ListFiles(ctx, dirID)
	if err != nil {
		return nil, map115Error("list files", err)
	}
	return toPluginEntries(files), nil
}

func (i *instance115) StatByPath(ctx context.Context, cleanPath string) (*vfsplugin.Entry, error) {
	trimmed := strings.TrimSpace(cleanPath)
	if pc, ok := strings.CutPrefix(trimmed, "pickcode:"); ok {
		f, err := i.driver.GetFileByPickCode(ctx, strings.TrimSpace(pc))
		if err != nil {
			return nil, map115Error("stat by pickcode", err)
		}
		return toPluginEntry(f), nil
	}
	f, err := i.driver.GetFileByPath(ctx, cleanPath)
	if err != nil {
		return nil, map115Error("stat by path", err)
	}
	return toPluginEntry(f), nil
}

func (i *instance115) StatByID(ctx context.Context, id string) (*vfsplugin.Entry, error) {
	f, err := i.driver.GetFileInfo(ctx, id)
	if err != nil {
		return nil, map115Error("stat by id", err)
	}
	return toPluginEntry(f), nil
}

func (i *instance115) MakeDir(ctx context.Context, parentRef, dirName string) (*vfsplugin.Entry, error) {
	parentID := strings.TrimSpace(parentRef)
	if parentID == "" || parentID == "/" {
		parentID = "0"
	}
	f, err := i.driver.MakeDir(ctx, parentID, dirName)
	if err != nil {
		return nil, map115Error("mkdir", err)
	}
	return toPluginEntry(f), nil
}

func (i *instance115) Move(ctx context.Context, dstDirRef string, refs ...string) error {
	if err := i.driver.Move(ctx, dstDirRef, refs...); err != nil {
		return map115Error("move", err)
	}
	return nil
}

func (i *instance115) Copy(ctx context.Context, dstDirRef string, refs ...string) error {
	if err := i.driver.Copy(ctx, dstDirRef, refs...); err != nil {
		return map115Error("copy", err)
	}
	return nil
}

func (i *instance115) Rename(ctx context.Context, ref, newName string) error {
	if err := i.driver.Rename(ctx, ref, newName); err != nil {
		return map115Error("rename", err)
	}
	return nil
}

func (i *instance115) Delete(ctx context.Context, refs ...string) error {
	if err := i.driver.Delete(ctx, refs...); err != nil {
		return map115Error("delete", err)
	}
	return nil
}

func (i *instance115) ExportTreeEntries(ctx context.Context, dirRef, rootPath string, timeout time.Duration) ([]vfsplugin.Entry, error) {
	dirID := strings.TrimSpace(dirRef)
	if dirID == "" || dirID == "/" {
		dirID = "0"
	}
	files, err := i.driver.ExportDirTreeEntries(ctx, dirID, rootPath, timeout)
	if err != nil {
		return nil, map115Error("export tree", err)
	}
	return toPluginEntries(files), nil
}

func (i *instance115) Search(ctx context.Context, keyword, dirRef string) ([]vfsplugin.Entry, error) {
	files, err := i.driver.Search(ctx, keyword, dirRef)
	if err != nil {
		return nil, map115Error("search", err)
	}
	return toPluginEntries(files), nil
}

func (i *instance115) GetSpaceInfo(ctx context.Context) (*vfsplugin.SpaceInfo, error) {
	info, err := i.driver.GetSpaceInfo(ctx)
	if err != nil {
		return nil, map115Error("space info", err)
	}
	return &vfsplugin.SpaceInfo{
		TotalSize: info.TotalSize,
		UsedSize:  info.UsedSize,
	}, nil
}

func (i *instance115) UploadStream(ctx context.Context, dstDirRef, fileName string, fileSize int64, reader io.ReadSeeker) error {
	return i.uploadFromReader(ctx, dstDirRef, fileName, fileSize, reader)
}

func (i *instance115) uploadStreamIO(ctx context.Context, dstDirRef, fileName string, fileSize int64, reader io.Reader) error {
	if rs, ok := reader.(io.ReadSeeker); ok {
		return i.uploadFromReader(ctx, dstDirRef, fileName, fileSize, rs)
	}
	tmp, err := os.CreateTemp("", "hg115-upload-*")
	if err != nil {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "create upload temp file: %v", err)
	}
	defer func() {
		name := tmp.Name()
		_ = tmp.Close()
		_ = os.Remove(name)
	}()
	written, err := io.Copy(tmp, reader)
	if err != nil {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "buffer upload stream: %v", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "rewind upload stream: %v", err)
	}
	if fileSize <= 0 {
		fileSize = written
	}
	return i.uploadFromReader(ctx, dstDirRef, fileName, fileSize, tmp)
}

func (i *instance115) uploadFromReader(ctx context.Context, dstDirRef, fileName string, fileSize int64, rs io.ReadSeeker) error {
	dirID := strings.TrimSpace(dstDirRef)
	if dirID == "" || dirID == "/" {
		dirID = "0"
	}
	if err := i.driver.UploadReader(ctx, dirID, fileName, fileSize, rs); err != nil {
		return map115Error("upload stream", err)
	}
	return nil
}

func (i *instance115) ResolveStream(ctx context.Context, ref, userAgent string) (*vfsplugin.StreamResolution, error) {
	return i.ResolveStreamWithContext(ctx, vfsplugin.StreamRequest{
		InstanceID: i.cfg.ID,
		Ref:        ref,
		UserAgent:  userAgent,
	})
}

func (i *instance115) ResolveStreamWithContext(ctx context.Context, req vfsplugin.StreamRequest) (*vfsplugin.StreamResolution, error) {
	pickCode := strings.TrimSpace(req.PickCode)
	ref := strings.TrimSpace(req.Ref)
	if pickCode == "" {
		if pc, ok := strings.CutPrefix(ref, "pickcode:"); ok {
			pickCode = strings.TrimSpace(pc)
		} else if looksLikePickCode(ref) {
			pickCode = ref
		}
	}
	if pickCode == "" {
		f, err := i.driver.GetFileByPath(ctx, clean115Path(ref))
		if err != nil {
			return nil, map115Error("stat file for stream", err)
		}
		if f == nil || f.PickCode == "" {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "file pickcode empty for %s", ref)
		}
		pickCode = f.PickCode
		if i.plugin != nil && i.plugin.state != nil {
			i.plugin.state.SetPickCode(clean115Path(ref), pickCode)
		}
	}
	info, err := i.driver.DownloadInfoWithUA(ctx, pickCode, normalizeUserAgent(req.UserAgent))
	if err != nil {
		return nil, map115Error("download info", err)
	}
	if info == nil || strings.TrimSpace(info.URL) == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "empty download url")
	}
	return &vfsplugin.StreamResolution{
		URL:        info.URL,
		FileName:   info.FileName,
		FileSize:   info.FileSize,
		Ref:        pickCode,
		Header:     info.Header,
		Mode:       vfsplugin.StreamModeRedirect,
		Account:    i.AccountName(),
		DriverType: "cookie",
	}, nil
}

// Compile check wrapper adapter matching vfsplugin.Uploader (io.Reader) while internal uses io.ReadSeeker.
type instance115Uploader struct {
	*instance115
}

func (u instance115Uploader) UploadStream(ctx context.Context, dstDirRef, fileName string, fileSize int64, reader io.Reader) error {
	return u.uploadStreamIO(ctx, dstDirRef, fileName, fileSize, reader)
}

type instance115Open struct {
	cfg    vfsplugin.InstanceConfig
	driver *p115open.Driver115Open
}

func newInstance115Open(cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	refreshToken := firstNonEmptyString(cfg.Token, extraString(cfg.Extra, "refresh_token"))
	if refreshToken == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "115 open instance %q missing refresh_token", cfg.Name)
	}
	clientID := extraString(cfg.Extra, "client_id")
	if clientID == "" {
		clientID = defaultOpen115QRClientID
	}
	d := p115open.NewDriver115OpenWithExpiry(
		clientID,
		refreshToken,
		extraString(cfg.Extra, "access_token"),
		int64(extraInt(cfg.Extra, "expires_in")),
		int64(extraInt(cfg.Extra, "token_obtained_at")),
	)
	d.SetAccountName(strings.TrimSpace(cfg.Name))
	return &instance115Open{cfg: cfg, driver: d}, nil
}

func (o *instance115Open) Kind() vfsplugin.Kind { return vfsplugin.Kind115 }
func (o *instance115Open) AccountName() string  { return strings.TrimSpace(o.cfg.Name) }
func (o *instance115Open) LoginCheck(_ context.Context) error {
	if err := o.driver.LoginCheck(); err != nil {
		return map115Error("115 open login check", err)
	}
	return nil
}
func (o *instance115Open) List(context.Context, string) ([]vfsplugin.Entry, error) {
	return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "115 开放平台实例暂不支持目录浏览")
}
func (o *instance115Open) StatByPath(context.Context, string) (*vfsplugin.Entry, error) {
	return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "115 开放平台实例暂不支持路径查询")
}
func (o *instance115Open) StatByID(context.Context, string) (*vfsplugin.Entry, error) {
	return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "115 开放平台实例暂不支持文件查询")
}
func (o *instance115Open) MakeDir(context.Context, string, string) (*vfsplugin.Entry, error) {
	return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "115 开放平台实例暂不支持创建目录")
}
func (o *instance115Open) Move(context.Context, string, ...string) error {
	return vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "115 开放平台实例暂不支持移动")
}
func (o *instance115Open) Copy(context.Context, string, ...string) error {
	return vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "115 开放平台实例暂不支持复制")
}
func (o *instance115Open) Rename(context.Context, string, string) error {
	return vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "115 开放平台实例暂不支持重命名")
}
func (o *instance115Open) Delete(context.Context, ...string) error {
	return vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "115 开放平台实例暂不支持删除")
}
func (o *instance115Open) ResolveStream(context.Context, string, string) (*vfsplugin.StreamResolution, error) {
	return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "115 开放平台实例暂不支持取链")
}
func (o *instance115Open) GetSpaceInfo(ctx context.Context) (*vfsplugin.SpaceInfo, error) {
	info, err := o.driver.GetAccountInfo(ctx)
	if err != nil {
		return nil, map115Error("115 open space info", err)
	}
	return &vfsplugin.SpaceInfo{TotalSize: info.TotalSize, UsedSize: info.UsedSize}, nil
}
func (o *instance115Open) ExecuteAction(ctx context.Context, actionID string, _ map[string]any) (*vfsplugin.ActionResponse, error) {
	if strings.TrimSpace(actionID) != "account_info" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "unsupported action for open115 instance: %s", actionID)
	}
	if err := o.driver.LoginCheck(); err != nil {
		return nil, map115Error("open115 login check", err)
	}
	info, err := o.driver.GetAccountInfo(ctx)
	if err != nil {
		return nil, map115Error("open115 account info", err)
	}
	data := map[string]any{
		"user_name":  info.UserName,
		"face":       info.Face,
		"level_name": info.LevelName,
		"expire":     info.Expire,
		"total_size": info.TotalSize,
		"used_size":  info.UsedSize,
	}
	if at := o.driver.GetAccessToken(); at != "" {
		data["access_token"] = at
	}
	if rt := o.driver.GetRefreshToken(); rt != "" {
		data["refresh_token"] = rt
	}
	if ei := o.driver.GetExpiresIn(); ei > 0 {
		data["expires_in"] = ei
		data["token_obtained_at"] = time.Now().Unix()
	}
	return &vfsplugin.ActionResponse{OK: true, Message: "获取 115 开放平台账号信息成功", Data: data}, nil
}

var (
	_ vfsplugin.Instance                  = instance115Uploader{}
	_ vfsplugin.StreamResolverWithContext = instance115Uploader{}
	_ vfsplugin.TreeExporter              = instance115Uploader{}
	_ vfsplugin.Searcher                  = instance115Uploader{}
	_ vfsplugin.Uploader                  = instance115Uploader{}
	_ vfsplugin.SpaceReporter             = instance115Uploader{}
	_ vfsplugin.ActionExecutor            = instance115Uploader{}
	_ vfsplugin.Instance                  = (*instance115Open)(nil)
	_ vfsplugin.SpaceReporter             = (*instance115Open)(nil)
	_ vfsplugin.ActionExecutor            = (*instance115Open)(nil)
)

func toPluginEntry(f *models.File) *vfsplugin.Entry {
	if f == nil {
		return nil
	}
	return &vfsplugin.Entry{
		ID:         f.ID,
		ParentID:   f.CID,
		Name:       f.Name,
		Path:       f.Path,
		Size:       f.Size,
		IsDir:      f.IsDir(),
		ModTime:    f.ModTime,
		CreateTime: f.CreateTime,
		Hash:       f.Sha1,
		Ref:        f.PickCode,
		ThumbURL:   f.ThumbURL,
	}
}

func toPluginEntries(files []models.File) []vfsplugin.Entry {
	out := make([]vfsplugin.Entry, 0, len(files))
	for i := range files {
		out = append(out, *toPluginEntry(&files[i]))
	}
	return out
}

func newCDNHTTPClient(cookieStr, proxyStr string) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	_ = cookieStr
	_ = proxyStr
	return &http.Client{
		Transport: transport,
		Timeout:   60 * time.Second,
	}
}

func map115Error(action string, err error) *vfsplugin.PluginError {
	if err == nil {
		return nil
	}
	var pe *vfsplugin.PluginError
	if errors.As(err, &pe) && pe != nil {
		return pe
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	switch {
	case is115SecurityBlockFailure(err):
		return vfsplugin.NewError(vfsplugin.ErrCodeRiskBlocked, "%s: %v", action, err)
	case strings.Contains(msg, "限流") || strings.Contains(msg, "405") || strings.Contains(msg, "429") || strings.Contains(lower, "rate"):
		return vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "%s: %v", action, err)
	case strings.Contains(msg, "未登录") || strings.Contains(msg, "失效") || strings.Contains(lower, "unauthorized") || strings.Contains(msg, "401"):
		return vfsplugin.NewError(vfsplugin.ErrCodeAuth, "%s: %v", action, err)
	case strings.Contains(msg, "不存在") || strings.Contains(lower, "not found"):
		return vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "%s: %v", action, err)
	default:
		return vfsplugin.NewError(vfsplugin.ErrCodeInternal, "%s: %v", action, err)
	}
}

func is115SecurityBlockFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "访问的URL可能对网站造成安全威胁") || strings.Contains(msg, "访问被阻断")
}

func looksLikePickCode(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && !strings.Contains(value, "/")
}

func clean115Path(path string) string {
	cleaned := strings.Trim(filepath.Clean(strings.TrimSpace(path)), "/")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func normalizeUserAgent(ua string) string {
	return strings.TrimSpace(ua)
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func maskLogValue(s string) string {
	if len(s) <= 8 {
		return s
	}
	return fmt.Sprintf("%s...%s", s[:4], s[len(s)-4:])
}
