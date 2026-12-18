package sdk

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	offlineSpaceEndpoint     = ApiOfflineSpaceUrl
	offlineAddSingleEndpoint = ApiAddOfflineSingleUrl
	offlineAddBatchEndpoint  = ApiAddOfflineUrl
)

// OfflineTask describe an offline downloading task.
type OfflineTask struct {
	InfoHash     string  `json:"info_hash"`
	Name         string  `json:"name"`
	Size         int64   `json:"size"`
	Url          string  `json:"url"`
	AddTime      int64   `json:"add_time"`
	Peers        int64   `json:"peers"`
	RateDownload float64 `json:"rateDownload"`
	Status       int     `json:"status"`
	Percent      float64 `json:"percentDone"`
	UpdateTime   int64   `json:"last_update"`
	LeftTime     int64   `json:"left_time"`
	FileID       string  `json:"file_id"`
	DelFileID    string  `json:"delete_file_id"`
	DirID        string  `json:"wp_path_id"`
	Move         int     `json:"move"`
}

func (t *OfflineTask) IsTodo() bool {
	return t.Status == 0
}

func (t *OfflineTask) IsRunning() bool {
	return t.Status == 1
}

func (t *OfflineTask) IsDone() bool {
	return t.Status == 2
}

func (t *OfflineTask) IsFailed() bool {
	return t.Status == -1
}

func (t *OfflineTask) GetStatus() string {
	if t.IsTodo() {
		return "准备开始离线下载"
	}
	if t.IsDone() {
		return "离线下载完成"
	}
	if t.IsFailed() {
		return "离线下载失败"
	}
	if t.IsRunning() {
		return "离线任务下载中"
	}
	return fmt.Sprintf("未知状态: %d", t.Status)
}

// ListOfflineTask list tasks
func (c *Pan115Client) ListOfflineTask(page int64) (OfflineTaskResp, error) {
	result := OfflineTaskResp{}
	if isCalledByAlistV3() {
		return result, ErrorNotSupportAlist
	}
	req := c.NewRequest().
		SetQueryParam("page", strconv.FormatInt(page, 10)).
		SetResult(&result).
		ForceContentType("application/json;charset=UTF-8")

	resp, err := req.Post(ApiListOfflineUrl)

	if err := CheckErr(err, &result, resp); err != nil {
		return OfflineTaskResp{}, err
	}
	return result, nil
}

// GetOfflineSpace retrieves the offline download quota info together with the
// ephemeral sign & timestamp required by 115's web/lixian endpoints.
func (c *Pan115Client) GetOfflineSpace() (OfflineSpaceResp, error) {
	return c.GetOfflineSpaceContext(context.Background())
}

// GetOfflineSpaceContext retrieves the offline download quota info with context cancellation support.
func (c *Pan115Client) GetOfflineSpaceContext(ctx context.Context) (OfflineSpaceResp, error) {
	result := OfflineSpaceResp{}
	req := c.NewRequest().
		SetQueryParam("_", strconv.FormatInt(time.Now().UnixMilli(), 10)).
		SetHeader("Referer", "https://115.com/").
		SetResult(&result).
		ForceContentType("application/json;charset=UTF-8")
	if ctx != nil {
		req.SetContext(ctx)
	}

	resp, err := req.Get(offlineSpaceEndpoint)
	if err := CheckErr(err, &result, resp); err != nil {
		return OfflineSpaceResp{}, err
	}
	if strings.TrimSpace(result.Sign) == "" || strings.TrimSpace(string(result.Time)) == "" {
		return OfflineSpaceResp{}, errors.New("115 offline space response missing sign or time")
	}
	return result, nil
}

// AddOfflineTaskURIs adds offline tasks by download URIs (magnet, ed2k, http/ftp)
// using 115's web/lixian endpoints authenticated with sign & time from GetOfflineSpace.
func (c *Pan115Client) AddOfflineTaskURIs(uris []string, saveDirID string, opts ...OfflineOption) (hashes []string, err error) {
	return c.AddOfflineTaskURIsContext(context.Background(), uris, saveDirID, opts...)
}

// AddOfflineTaskURIsContext adds offline tasks by download URIs with context cancellation support.
func (c *Pan115Client) AddOfflineTaskURIsContext(ctx context.Context, uris []string, saveDirID string, opts ...OfflineOption) (hashes []string, err error) {
	if isCalledByAlistV3() {
		return nil, ErrorNotSupportAlist
	}
	opt := DefaultOfflineOptions()
	for _, o := range opts {
		o(&opt)
	}

	count := len(uris)
	if count == 0 {
		return nil, nil
	}

	if c.UserID <= 0 {
		userInfo, err := c.GetUser()
		if err != nil {
			return nil, err
		}
		c.UserID = userInfo.UserID
	}

	space, err := c.GetOfflineSpaceContext(ctx)
	if err != nil {
		return nil, err
	}

	wpPathID := strings.TrimSpace(saveDirID)
	if wpPathID == "" {
		wpPathID = "0"
	}

	uidStr := strconv.FormatInt(c.UserID, 10)
	if count == 1 {
		form := url.Values{
			"url":        {uris[0]},
			"savepath":   {""},
			"wp_path_id": {wpPathID},
			"uid":        {uidStr},
			"sign":       {space.Sign},
			"time":       {string(space.Time)},
		}
		result := OfflineAddSingleResponse{}
		req := c.NewRequest().
			SetHeader("Referer", "https://115.com/").
			SetFormDataFromValues(form).
			SetResult(&result).
			ForceContentType("application/json;charset=UTF-8")
		if ctx != nil {
			req.SetContext(ctx)
		}

		resp, err := req.Post(offlineAddSingleEndpoint)
		if err := CheckErr(err, &result, resp); err != nil {
			if h := strings.TrimSpace(result.InfoHash); h != "" {
				return []string{h}, err
			}
			return nil, err
		}
		return []string{strings.TrimSpace(result.InfoHash)}, nil
	}

	form := url.Values{
		"savepath":   {""},
		"wp_path_id": {wpPathID},
		"uid":        {uidStr},
		"sign":       {space.Sign},
		"time":       {string(space.Time)},
	}
	for i, uri := range uris {
		form.Set(fmt.Sprintf("url[%d]", i), uri)
	}

	result := OfflineAddUrlResponse{}
	req := c.NewRequest().
		SetHeader("Referer", "https://115.com/").
		SetFormDataFromValues(form).
		SetResult(&result).
		ForceContentType("application/json;charset=UTF-8")
	if ctx != nil {
		req.SetContext(ctx)
	}

	resp, err := req.Post(offlineAddBatchEndpoint)
	if err := CheckErr(err, &result, resp); err != nil {
		return nil, err
	}

	hashes = make([]string, len(result.Result))
	var firstItemErr error
	for i, task := range result.Result {
		hashes[i] = strings.TrimSpace(task.InfoHash)
		if !task.State && firstItemErr == nil {
			body := ""
			if resp != nil {
				body = string(resp.Body())
			}
			firstItemErr = task.Err(body)
		}
	}
	if firstItemErr != nil {
		return hashes, firstItemErr
	}
	return hashes, nil
}

// DeleteOfflineTasks deletes tasks.
func (c *Pan115Client) DeleteOfflineTasks(hashes []string, deleteFiles bool) error {
	if isCalledByAlistV3() {
		return ErrorNotSupportAlist
	}
	form := url.Values{}
	for i, hash := range hashes {
		form.Set(fmt.Sprintf("hash[%d]", i), hash)
	}

	form.Set("flag", "0")
	if deleteFiles {
		form.Set("flag", "1")
	}

	result := MkdirResp{}
	req := c.NewRequest().
		SetFormDataFromValues(form).
		SetResult(&result).
		ForceContentType("application/json;charset=UTF-8")

	resp, err := req.Post(ApiDelOfflineUrl)
	return CheckErr(err, &result, resp)
}

// ClearOfflineTasks deletes tasks.
func (c *Pan115Client) ClearOfflineTasks(clearFlag int64) error {
	form := url.Values{}
	form.Set("flag", strconv.FormatInt(int64(clearFlag), 10))

	result := MkdirResp{}
	req := c.NewRequest().
		SetFormDataFromValues(form).
		SetResult(&result).
		ForceContentType("application/json;charset=UTF-8")

	resp, err := req.Post(ApiClearOfflineUrl)
	return CheckErr(err, &result, resp)
}

type OfflineSpaceResp struct {
	BasicResp
	Sign string    `json:"sign"`
	Time IntString `json:"time"`
}

type OfflineAddSingleResponse struct {
	BasicResp
	InfoHash string `json:"info_hash"`
	Name     string `json:"name"`
	Url      string `json:"url"`
}

type OfflineAddUrlResponse struct {
	BasicResp
	Result []OfflineTaskResponse `json:"result"`
}
type OfflineTaskResponse struct {
	BasicResp
	InfoHash string `json:"info_hash"`
	Url      string `json:"url"`
}

type OfflineTaskResp struct {
	BasicResp
	Total     int64          `json:"total"`
	Count     int64          `json:"count"`
	PageRow   int64          `json:"page_row"`
	PageCount int64          `json:"page_count"`
	Page      int64          `json:"page"`
	Quota     int64          `json:"quota"`
	Tasks     []*OfflineTask `json:"tasks"`
}
