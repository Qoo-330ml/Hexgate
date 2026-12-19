package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"path"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/httpx"
	crypto "github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/crypto/m115"
	"github.com/go-resty/resty/v2"
)

type FileDownloadUrl struct {
	Client float64 `json:"client"`
	OSSID  string  `json:"oss_id"`
	Url    string  `json:"url"`
}

type DownloadInfo struct {
	FileName string          `json:"file_name"`
	FileSize StringInt64     `json:"file_size"`
	PickCode string          `json:"pick_code"`
	Url      FileDownloadUrl `json:"url"`
	Header   http.Header
}

// downloadRequestTimeout 是 DownloadInfo.Get 单次下载的默认整体超时。
// 下载内容会整份读入内存（见 MaxFileDownloadBytes 上限），因此必须有时长上界；
// 需要自定义时长时用 GetWithContext 传入带 deadline 的 ctx。
// 抽成变量是为了让测试能缩短它，避免用例等满 5 分钟。
var downloadRequestTimeout = 5 * time.Minute

// Get Download file from download info url
func (info *DownloadInfo) Get() (io.ReadSeeker, error) {
	ctx, cancel := context.WithTimeout(context.Background(), downloadRequestTimeout)
	defer cancel()
	return info.GetWithContext(ctx)
}

// GetWithContext 语义同 Get，但请求与响应体传输的时长由 ctx 控制。
// 应传入带 deadline 的 ctx；ctx 为 nil 时退回 downloadRequestTimeout，不会变成无上界请求。
func (info *DownloadInfo) GetWithContext(ctx context.Context) (io.ReadSeeker, error) {
	return info.getWithLimit(ctx, httpx.MaxFileDownloadBytes)
}

// getWithLimit 是 Get/GetWithContext 的实现，maxBytes 为响应体读取上限（抽成参数便于测试超限分支）。
func (info *DownloadInfo) getWithLimit(ctx context.Context, maxBytes int64) (io.ReadSeeker, error) {
	if ctx == nil {
		// nil ctx 不能静默降级为 Background：那样会重新失去时长上界，
		// 因此退回 Get() 使用的默认整体超时。
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), downloadRequestTimeout)
		defer cancel()
	}
	// 走 httpx.Streaming()：不设 client 整体超时，时长交给 ctx；
	// SetDoNotParseResponse 让 resty 不预读 body，从而能按上限读取。
	req := resty.NewWithClient(httpx.Streaming()).R().
		SetContext(ctx).
		SetHeaderMultiValues(info.Header).
		SetDoNotParseResponse(true)
	resp, err := req.Get(info.Url.Url)
	if err != nil {
		return nil, err
	}
	raw := resp.RawBody()
	if raw == nil {
		return nil, ErrUnexpected
	}
	defer raw.Close()

	if statusCode := resp.StatusCode(); statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(raw, 64<<10))
		return nil, fmt.Errorf("download failed with HTTP %d", statusCode)
	}

	data, err := httpx.ReadAllLimited(raw, maxBytes)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(data), nil
}

type DownloadData map[string]*DownloadInfo

// DownloadWithUA get download info with pickcode and user agent
func (c *Pan115Client) DownloadWithUA(pickCode, ua string) (*DownloadInfo, error) {
	return c.DownloadWithUAContext(context.Background(), pickCode, ua)
}

func (c *Pan115Client) DownloadWithUAContext(ctx context.Context, pickCode, ua string) (*DownloadInfo, error) {
	key := crypto.GenerateKey()

	result := DownloadResp{}
	params, err := json.Marshal(map[string]string{"pickcode": pickCode})
	if err != nil {
		return nil, err
	}

	data := crypto.Encode(params, key)
	req := c.NewRequest().SetContext(ctx).
		SetQueryParam("t", Now().String()).
		SetFormData(map[string]string{"data": data}).
		ForceContentType("application/json").
		SetResult(&result)
	if len(ua) > 0 {
		req = req.SetHeader("User-Agent", ua)
	}
	resp, err := req.Post(ApiDownloadGetUrl)

	if err := CheckErr(err, &result, resp); err != nil {
		return nil, err
	}
	bytes, err := crypto.Decode(string(result.EncodedData), key)
	if err != nil {
		return nil, err
	}

	downloadInfo := DownloadData{}
	if err := json.Unmarshal(bytes, &downloadInfo); err != nil {
		return nil, err
	}

	for _, info := range downloadInfo {
		if info.FileSize < 0 {
			return nil, ErrDownloadEmpty
		}
		if strings.TrimSpace(info.FileName) == "" {
			info.FileName = extractFileNameFromDownloadURL(info.Url.Url)
		}
		info.Header = buildDownloadHeaders(resp.Request.Header, resp.Cookies())
		return info, nil
	}
	return nil, ErrUnexpected
}

// DownloadWithUAByAndroidAPI get download info with pickcode and user agent
func (c *Pan115Client) DownloadWithUAByAndroidAPI(pickCode string, ua string) (*DownloadInfo, error) {
	return c.DownloadWithUAByAndroidAPIContext(context.Background(), pickCode, ua)
}

func (c *Pan115Client) DownloadWithUAByAndroidAPIContext(ctx context.Context, pickCode string, ua string) (*DownloadInfo, error) {
	key := crypto.GenerateKey()

	result := DownloadResp{}
	params, err := json.Marshal(map[string]string{"pick_code": pickCode})
	if err != nil {
		return nil, err
	}

	data := crypto.Encode(params, key)
	req := c.NewRequest().SetContext(ctx).
		SetQueryParam("t", Now().String()).
		SetFormData(map[string]string{"data": data}).
		ForceContentType("application/json").
		SetResult(&result)
	if len(ua) > 0 {
		req = req.SetHeader("User-Agent", ua)
	}
	resp, err := req.Post(AndroidApiDownloadGetUrl)

	if err := CheckErr(err, &result, resp); err != nil {
		return nil, err
	}
	bytes, err := crypto.Decode(string(result.EncodedData), key)
	if err != nil {
		return nil, err
	}

	infoResp := struct {
		URL      string `json:"url"`
		FileName string `json:"file_name"`
		FN       string `json:"fn"`
	}{}
	if err := json.Unmarshal(bytes, &infoResp); err != nil {
		return nil, err
	}

	fileName := strings.TrimSpace(infoResp.FileName)
	if fileName == "" {
		fileName = strings.TrimSpace(infoResp.FN)
	}
	if fileName == "" {
		fileName = extractFileNameFromDownloadURL(infoResp.URL)
	}

	info := DownloadInfo{
		FileName: fileName,
		Url: FileDownloadUrl{
			Url: infoResp.URL,
		},
		PickCode: pickCode,
		Header:   buildDownloadHeaders(resp.Request.Header, resp.Cookies()),
	}

	return &info, nil
}

func extractFileNameFromDownloadURL(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	u, err := neturl.Parse(rawURL)
	if err != nil || u.Path == "" || strings.HasSuffix(u.Path, "/") {
		return ""
	}
	base := strings.TrimSpace(path.Base(u.Path))
	if base == "" || base == "." || base == ".." || base == "/" {
		return ""
	}
	ext := strings.TrimSpace(path.Ext(base))
	if len(ext) < 2 || len(ext) > 10 || base == ext {
		return ""
	}
	return base
}

// Download get download info with pickcode
func (c *Pan115Client) Download(pickCode string) (*DownloadInfo, error) {
	return c.DownloadWithUA(pickCode, "")
}

func buildDownloadHeaders(requestHeaders http.Header, responseCookies []*http.Cookie) http.Header {
	headers := requestHeaders.Clone()
	if len(responseCookies) == 0 {
		return headers
	}

	cookies := make([]string, 0, len(responseCookies)+1)
	if existing := strings.TrimSpace(headers.Get("Cookie")); existing != "" {
		cookies = append(cookies, existing)
	}
	for _, cookie := range responseCookies {
		if cookie == nil {
			continue
		}
		cookies = append(cookies, cookie.String())
	}
	if len(cookies) > 0 {
		headers.Set("Cookie", strings.Join(cookies, "; "))
	}
	return headers
}

type SharedDownloadInfo struct {
	FileID   string      `json:"fid"`
	FileName string      `json:"fn"`
	FileSize StringInt64 `json:"fs"`
	URL      struct {
		URL    string `json:"url"`
		Client int    `json:"client"`
		Desc   any    `json:"desc"`
		Isp    any    `json:"isp"`
		OSSID  string `json:"oss_id"`
		OOID   string `json:"ooid"`
	} `json:"url"`
}

// DownloadByShareCode get download info with share code
func (c *Pan115Client) DownloadByShareCode(shareCode, receiveCode, fileID string) (*SharedDownloadInfo, error) {
	return c.DownloadByShareCodeWithUA("", shareCode, receiveCode, fileID)
}

func (c *Pan115Client) DownloadByShareCodeWithUA(ua, shareCode, receiveCode, fileID string) (*SharedDownloadInfo, error) {
	if isCalledByAlistV3() {
		return nil, ErrorNotSupportAlist
	}
	result := DownloadShareResp{}
	params := map[string]string{
		"share_code":   shareCode,
		"receive_code": receiveCode,
		"file_id":      fileID,
		"dl":           "1",
	}

	req := c.NewRequest().
		SetQueryParams(params).
		ForceContentType("application/json").
		SetHeader("referer", BuildShareReferer(shareCode, receiveCode)).
		SetResult(&result)

	if len(ua) > 0 {
		req = req.SetHeader("User-Agent", ua)
	}
	resp, err := req.Get(ApiDownloadGetShareUrl)

	if err := CheckErr(err, &result, resp); err != nil {
		return nil, err
	}

	downloadInfo := result.Data
	return &downloadInfo, nil
}
