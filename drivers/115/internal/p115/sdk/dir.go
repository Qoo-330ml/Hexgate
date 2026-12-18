package sdk

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-resty/resty/v2"
)

// ErrDirNotFound 表示 115 返回的目录 cid 与请求不一致（目标目录不存在或已删除）。
var ErrDirNotFound = errors.New("115 目录不存在或已失效")

// Mkdir make a new directory which name and parent directory id, return directory id
func (c *Pan115Client) Mkdir(parentID string, name string) (string, error) {
	result := MkdirResp{}
	form := map[string]string{
		"pid":   parentID,
		"cname": name,
	}
	req := c.NewRequest().
		SetFormData(form).
		SetResult(&result).
		ForceContentType("application/json;charset=UTF-8")

	resp, err := req.Post(ApiDirAdd)

	err = CheckErr(err, &result, resp)
	if err != nil {
		return "", err
	}
	return string(result.CategoryID), nil
}

// List list all files and directories
func (c *Pan115Client) List(dirID string, opts ...ListOption) (*[]File, error) {
	return c.ListWithLimit(dirID, FileListLimit, opts...)
}

const MaxDirPageLimit = 1150

// ListWithLimit list all files and directories with limit
func (c *Pan115Client) ListWithLimit(dirID string, limit int64, opts ...ListOption) (*[]File, error) {
	if isCalledByAlistV3() {
		return nil, ErrorNotSupportAlist
	}
	if limit <= 0 || limit > MaxDirPageLimit {
		limit = MaxDirPageLimit
	}

	o := DefaultListOptions()
	if len(opts) > 0 {
		for _, opt := range opts {
			opt(o)
		}
	}

	apiURLs := o.ApiURLs
	var files []File
	offset := int64(0)
	apiTry := 0
	for i := 0; ; i++ {
		apiURL := apiURLs[i%len(apiURLs)]
		req := c.NewRequest().ForceContentType("application/json;charset=UTF-8")
		getFilesOpts := []GetFileOptions{
			WithApiURL(apiURL),
			WithLimit(limit),
			WithOffset(offset),
		}
		result, err := GetFiles(req, dirID, getFilesOpts...)
		if err != nil {
			if errors.Is(err, ErrRateLimited) || errors.Is(err, ErrRiskBlocked) ||
				errors.Is(err, ErrNotLogin) || errors.Is(err, ErrExpiredCookie) {
				return nil, err
			}
			apiTry++
			if apiTry < len(apiURLs) {
				continue
			}
			return nil, err
		}
		apiTry = 0
		if len(result.Files) == 0 {
			break
		}
		for _, fileInfo := range result.Files {
			files = append(files, *(&File{}).from(&fileInfo))
		}
		nextOffset := int64(result.Offset) + limit
		if nextOffset <= offset {
			nextOffset = offset + int64(len(result.Files))
		}
		offset = nextOffset
		if offset >= int64(result.Count) {
			break
		}
	}
	return &files, nil
}

// ListPage list files and directories with page
func (c *Pan115Client) ListPage(dirID string, offset, limit int64, opts ...ListOption) (*[]File, error) {
	return c.ListPageContext(context.Background(), dirID, offset, limit, opts...)
}

// ListPageContext lists a single page of files and directories with context cancellation support.
func (c *Pan115Client) ListPageContext(ctx context.Context, dirID string, offset, limit int64, opts ...ListOption) (*[]File, error) {
	files, _, _, _, err := c.ListPageWithMetaContext(ctx, dirID, offset, limit, opts...)
	if err != nil {
		return nil, err
	}
	return &files, nil
}

// ListPageWithMetaContext fetches a single directory page (show_dir=1) and returns the converted files,
// raw page item count, total count reported by 115, and the next offset.
func (c *Pan115Client) ListPageWithMetaContext(ctx context.Context, dirID string, offset, limit int64, opts ...ListOption) ([]File, int, int64, int64, error) {
	if isCalledByAlistV3() {
		return nil, 0, 0, offset, ErrorNotSupportAlist
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, offset, err
	}
	if limit <= 0 || limit > MaxDirPageLimit {
		limit = MaxDirPageLimit
	}
	if offset < 0 {
		offset = 0
	}
	o := DefaultListOptions()
	if len(opts) > 0 {
		for _, opt := range opts {
			opt(o)
		}
	}

	apiURLs := o.ApiURLs
	req := c.NewRequest().SetContext(ctx).ForceContentType("application/json;charset=UTF-8")
	getFilesOpts := []GetFileOptions{
		WithApiURL(apiURLs[0]),
		WithLimit(limit),
		WithOffset(offset),
	}
	result, err := GetFiles(req, dirID, getFilesOpts...)
	if err != nil {
		return nil, 0, 0, offset, err
	}
	totalCount := int64(result.Count)
	if totalCount <= offset {
		return []File{}, 0, totalCount, offset, nil
	}
	rawCount := len(result.Files)
	files := make([]File, 0, rawCount)
	for _, fileInfo := range result.Files {
		files = append(files, *(&File{}).from(&fileInfo))
	}
	nextOffset := int64(result.Offset) + limit
	if nextOffset <= offset {
		nextOffset = offset + int64(rawCount)
	}
	return files, rawCount, totalCount, nextOffset, nil
}

// ListFlatPage fetches a single page of descendant files under dirID using show_dir=0
// (flat recursive file listing without folders). It returns the non-directory files on the page,
// the raw item count returned by 115, total count reported by 115, and the next offset.
func (c *Pan115Client) ListFlatPage(dirID string, offset, limit int64) ([]File, int, int64, int64, error) {
	return c.ListFlatPageWithTypeContext(context.Background(), dirID, offset, limit, 0)
}

// ListFlatPageWithType is like ListFlatPage but optionally passes 115's server-side `type` filter
// (e.g., 4 = video) to skip non-matching files before pagination.
func (c *Pan115Client) ListFlatPageWithType(dirID string, offset, limit int64, fileType int) ([]File, int, int64, int64, error) {
	return c.ListFlatPageWithTypeContext(context.Background(), dirID, offset, limit, fileType)
}

// ListFlatPageWithTypeContext is like ListFlatPageWithType with context cancellation support.
func (c *Pan115Client) ListFlatPageWithTypeContext(ctx context.Context, dirID string, offset, limit int64, fileType int) ([]File, int, int64, int64, error) {
	if isCalledByAlistV3() {
		return nil, 0, 0, offset, ErrorNotSupportAlist
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, offset, err
	}
	if limit <= 0 || limit > MaxDirPageLimit {
		limit = MaxDirPageLimit
	}
	if offset < 0 {
		offset = 0
	}
	req := c.NewRequest().SetContext(ctx).ForceContentType("application/json;charset=UTF-8")
	opts := []GetFileOptions{
		WithApiURL(ApiFileList),
		WithShowDirEnable(false),
		WithLimit(limit),
		WithOffset(offset),
	}
	if fileType > 0 {
		opts = append(opts, WithType(fileType))
	}
	result, err := GetFiles(req, dirID, opts...)
	if err != nil {
		return nil, 0, 0, offset, err
	}
	rawCount := len(result.Files)
	files := make([]File, 0, rawCount)
	for _, fileInfo := range result.Files {
		f := *(&File{}).from(&fileInfo)
		if f.IsDirectory {
			continue
		}
		files = append(files, f)
	}
	nextOffset := int64(result.Offset) + limit
	if nextOffset <= offset {
		nextOffset = offset + int64(rawCount)
	}
	return files, rawCount, int64(result.Count), nextOffset, nil
}

func GetFiles(req *resty.Request, dirID string, opts ...GetFileOptions) (*FileListResp, error) {
	if dirID == "" {
		dirID = "0"
	}
	o := DefaultGetFileOptions()
	if len(opts) > 0 {
		for _, opt := range opts {
			opt(o)
		}
	}
	result := FileListResp{}
	params := map[string]string{
		"aid":              "1",
		"cid":              dirID,
		"o":                o.GetOrder(),
		"asc":              o.GetAsc(),
		"offset":           o.GetOffset(),
		"show_dir":         o.GetshowDir(),
		"limit":            o.GetPageSize(),
		"snap":             "0",
		"natsort":          "0",
		"record_open_time": "1",
		"format":           "json",
		"fc_mix":           "0",
	}
	if t := o.GetType(); t != "" {
		params["type"] = t
	}
	req = req.SetQueryParams(params).
		SetResult(&result)
	resp, err := req.Get(o.GetApiURL())
	if err = CheckErr(err, &result, resp); err != nil {
		return &FileListResp{}, err
	}
	if dirID != string(result.CategoryID) {
		return &FileListResp{}, fmt.Errorf("%w: 请求 cid=%s, 返回 cid=%s", ErrDirNotFound, dirID, string(result.CategoryID))
	}
	return &result, err
}

func (c *Pan115Client) DirName2CID(dir string) (*APIGetDirIDResp, error) {
	result := APIGetDirIDResp{}
	dir = strings.TrimPrefix(dir, "/")
	req := c.NewRequest().ForceContentType("application/json;charset=UTF-8")
	req.SetQueryParam("path", dir).SetResult(&result)
	resp, err := req.Get(ApiDirName2CID)
	if err = CheckErr(err, &result, resp); err != nil {
		return nil, err
	}
	return &result, err
}
