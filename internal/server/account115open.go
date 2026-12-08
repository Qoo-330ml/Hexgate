package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/driver115open"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func save115OpenTokenToConfigWithExpiry(cfgPath, accountName, accessToken, refreshToken string, expiresIn, tokenObtainedAt int64) {
	err := gcfg.Update(cfgPath, func(cfg *gcfg.Config) error {
		for i := range cfg.Open115.Accounts {
			matched := accountName != "" && cfg.Open115.Accounts[i].Name == accountName
			matched = matched || accountName == "" && refreshToken != "" && cfg.Open115.Accounts[i].RefreshToken == refreshToken
			if matched {
				cfg.Open115.Accounts[i].AccessToken = accessToken
				if refreshToken != "" {
					cfg.Open115.Accounts[i].RefreshToken = refreshToken
				}
				if expiresIn > 0 {
					cfg.Open115.Accounts[i].ExpiresIn = expiresIn
				}
				if tokenObtainedAt > 0 {
					cfg.Open115.Accounts[i].TokenObtainedAt = tokenObtainedAt
				}
				break
			}
		}
		return nil
	})
	if err != nil {
		logger.Warnf("保存 115Open token 到配置文件失败: %v", err)
	}
}

func open115QRCodeToken(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": "加载配置失败"})
		return
	}

	clientID := cfg.Open115.ClientID
	if clientID == "" {
		clientID = "100195135"
	}

	d := driver115open.NewDriver115Open(clientID, "", "")
	resp, err := d.AuthDeviceCode(context.Background())
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"state": true,
		"data": gin.H{
			"uid":           resp.Data.UID,
			"time":          resp.Data.Time,
			"qrcode":        resp.Data.QRCode,
			"sign":          resp.Data.Sign,
			"code_verifier": resp.CodeVerifier,
		},
	})
}

func open115QRCodeStatus(c *gin.Context) {
	var req struct {
		UID          string `json:"uid"`
		CodeVerifier string `json:"code_verifier"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": "请求格式错误"})
		return
	}

	if req.UID == "" || req.CodeVerifier == "" {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": "缺少参数 uid/code_verifier"})
		return
	}

	cfg, _ := gcfg.Load(configPath)
	clientID := cfg.Open115.ClientID
	if clientID == "" {
		clientID = "100195135"
	}

	d := driver115open.NewDriver115Open(clientID, "", "")
	result, err := d.CodeToToken(context.Background(), req.UID, req.CodeVerifier)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": err.Error()})
		return
	}

	if result.Data.AccessToken != "" {
		c.JSON(http.StatusOK, gin.H{
			"state":  true,
			"status": "success",
			"data": gin.H{
				"access_token":  result.Data.AccessToken,
				"refresh_token": result.Data.RefreshToken,
				"expires_in":    result.Data.ExpiresIn,
				"open_id":       result.Data.OpenID,
			},
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"state":   true,
		"status":  "pending",
		"message": result.GetMsg(),
	})
}

func open115QRCodeResult(c *gin.Context) {
	var req struct {
		UID          string `json:"uid"`
		CodeVerifier string `json:"code_verifier"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": "请求格式错误"})
		return
	}

	if req.UID == "" {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": "缺少 uid"})
		return
	}

	cfg, _ := gcfg.Load(configPath)
	clientID := cfg.Open115.ClientID
	if clientID == "" {
		clientID = "100195135"
	}

	d := driver115open.NewDriver115Open(clientID, "", "")
	tokenResp, err := d.CodeToToken(context.Background(), req.UID, req.CodeVerifier)
	if err != nil {
		store.LogSystem("error", "115open", fmt.Sprintf("115 开放平台扫码登录失败: %v", err))
		c.JSON(http.StatusOK, gin.H{"state": false, "error": err.Error()})
		return
	}

	if tokenResp.Data.AccessToken == "" {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": "尚未扫码或扫码未确认"})
		return
	}

	store.LogSystem("success", "115open", "115 开放平台扫码登录成功")

	c.JSON(http.StatusOK, gin.H{
		"state": true,
		"data": gin.H{
			"access_token":  tokenResp.Data.AccessToken,
			"refresh_token": tokenResp.Data.RefreshToken,
			"expires_in":    tokenResp.Data.ExpiresIn,
			"open_id":       tokenResp.Data.OpenID,
		},
	})
}

func open115AccountInfo(c *gin.Context) {
	var req struct {
		AccountName     string `json:"account_name"`
		RefreshToken    string `json:"refresh_token"`
		AccessToken     string `json:"access_token"`
		ExpiresIn       int64  `json:"expires_in"`
		TokenObtainedAt int64  `json:"token_obtained_at"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	if req.RefreshToken == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缺少 refresh_token"})
		return
	}

	cfg, _ := gcfg.Load(configPath)
	clientID := cfg.Open115.ClientID
	if clientID == "" {
		clientID = "100195135"
	}

	d := driver115open.NewDriver115OpenWithExpiry(clientID, req.RefreshToken, req.AccessToken, req.ExpiresIn, req.TokenObtainedAt)
	d.SetAccountName(req.AccountName)
	d.SetOnTokenRefresh(func(accessToken, refreshToken string) {
		save115OpenTokenToConfigWithExpiry(configPath, req.AccountName, accessToken, refreshToken, d.GetExpiresIn(), time.Now().Unix())
	})
	if err := d.LoginCheck(); err != nil {
		errMsg := err.Error()
		store.LogSystem("warn", "115open", fmt.Sprintf("获取 115 开放平台账号信息失败: %v", err))
		if strings.Contains(errMsg, "refresh token failed") || strings.Contains(errMsg, "refresh_token is empty") {
			c.JSON(http.StatusOK, gin.H{"error": "refresh_token 已过期或无效，请扫码重新登录"})
		} else if strings.Contains(errMsg, "get user info failed after refresh") {
			c.JSON(http.StatusOK, gin.H{"error": "access_token 已失效且刷新失败，请稍后重试"})
		} else {
			c.JSON(http.StatusOK, gin.H{"error": errMsg})
		}
		return
	}

	info, err := d.GetAccountInfo(context.Background())
	if err != nil {
		store.LogSystem("warn", "115open", fmt.Sprintf("获取 115 开放平台账号信息失败: %v", err))
		c.JSON(http.StatusOK, gin.H{"error": err.Error()})
		return
	}

	store.LogSystem("success", "115open", fmt.Sprintf("获取 115 开放平台账号信息成功: %s", info.UserName))

	result := gin.H{
		"user_name":  info.UserName,
		"face":       info.Face,
		"level_name": info.LevelName,
		"expire":     info.Expire,
		"total_size": info.TotalSize,
		"used_size":  info.UsedSize,
	}

	if at := d.GetAccessToken(); at != "" {
		result["access_token"] = at
	}
	if rt := d.GetRefreshToken(); rt != "" {
		result["refresh_token"] = rt
	}
	if ei := d.GetExpiresIn(); ei > 0 {
		result["expires_in"] = ei
		result["token_obtained_at"] = time.Now().Unix()
	}

	c.JSON(http.StatusOK, result)
}

func open115AuthorizeURL(c *gin.Context) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": "加载配置失败"})
		return
	}

	clientID := cfg.Open115.ClientID
	if clientID == "" {
		c.JSON(http.StatusOK, gin.H{"state": false, "error": "未配置 client_id，请先在 115 开放平台配置中填写 Client ID"})
		return
	}

	redirectURI := cfg.Open115.RedirectURI
	if redirectURI == "" {
		scheme := "http"
		if c.Request.TLS != nil || c.GetHeader("X-Forwarded-Proto") == "https" {
			scheme = "https"
		}
		redirectURI = fmt.Sprintf("%s://%s/api/115/open/callback", scheme, c.Request.Host)
	}

	state := fmt.Sprintf("%d", time.Now().UnixNano())

	d := driver115open.NewDriver115Open(clientID, "", "")
	authURL := d.GetAuthorizeURL(clientID, redirectURI, state)

	c.JSON(http.StatusOK, gin.H{
		"state":         true,
		"authorize_url": authURL,
		"redirect_uri":  redirectURI,
		"state_param":   state,
	})
}

func open115Callback(c *gin.Context) {
	code := c.Query("code")
	_ = c.Query("state")
	errorMsg := c.Query("error")
	errorDesc := c.Query("error_description")

	if errorMsg != "" {
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(renderOAuthResultPage("授权失败", fmt.Sprintf("授权失败: %s - %s", errorMsg, errorDesc), "", "")))
		return
	}

	if code == "" {
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(renderOAuthResultPage("授权失败", "授权失败: 未获取到授权码", "", "")))
		return
	}

	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(renderOAuthResultPage("授权失败", fmt.Sprintf("加载配置失败: %v", err), "", "")))
		return
	}

	clientID := cfg.Open115.ClientID
	clientSecret := cfg.Open115.ClientSecret
	redirectURI := cfg.Open115.RedirectURI

	if redirectURI == "" {
		scheme := "http"
		if c.Request.TLS != nil || c.GetHeader("X-Forwarded-Proto") == "https" {
			scheme = "https"
		}
		redirectURI = fmt.Sprintf("%s://%s/api/115/open/callback", scheme, c.Request.Host)
	}

	if clientID == "" || clientSecret == "" {
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(renderOAuthResultPage("授权失败", "未配置 client_id 或 client_secret", "", "")))
		return
	}

	d := driver115open.NewDriver115Open(clientID, "", "")
	tokenResp, err := d.AuthCodeToToken(context.Background(), clientID, clientSecret, code, redirectURI)
	if err != nil {
		store.LogSystem("error", "115open", fmt.Sprintf("115 开放平台 OAuth 授权码换 Token 失败: %v", err))
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(renderOAuthResultPage("授权失败", fmt.Sprintf("获取 Token 失败: %v", err), "", "")))
		return
	}

	accessToken := tokenResp.Data.AccessToken
	refreshToken := tokenResp.Data.RefreshToken

	store.LogSystem("success", "115open", "115 开放平台 OAuth 网页授权登录成功")

	c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(renderOAuthResultPage(
		"授权成功",
		"授权成功！请复制以下 Token 到 Hexgate 管理面板的 115 开放平台配置中",
		accessToken, refreshToken)))
}

func renderOAuthResultPage(title, message, accessToken, refreshToken string) string {
	tokenHTML := ""
	if accessToken != "" || refreshToken != "" {
		if refreshToken != "" {
			tokenHTML += fmt.Sprintf(`<label>Refresh Token</label><div class="token-box">%s</div>`, refreshToken)
		}
		if accessToken != "" {
			tokenHTML += fmt.Sprintf(`<label>Access Token</label><div class="token-box">%s</div>`, accessToken)
		}
	}
	return fmt.Sprintf(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>%s</title>
<style>body{font-family:-apple-system,BlinkMacSystemFont,sans-serif;max-width:600px;margin:40px auto;padding:0 20px}
.token-box{background:#f5f5f5;border-radius:8px;padding:12px;margin:8px 0;word-break:break-all;font-family:monospace;font-size:14px;user-select:all}
label{font-weight:600;display:block;margin-top:12px;color:#555}</style></head>
<body><h2>%s</h2>%s</body></html>`, title, message, tokenHTML)
}
