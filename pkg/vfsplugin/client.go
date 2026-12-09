package vfsplugin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"time"
)

// Client communicates with a plugin server over a Unix Domain Socket.
type Client struct {
	socketPath   string
	metaClient   *http.Client
	streamClient *http.Client
}

// NewClient constructs a UDS RPC client targeting socketPath.
func NewClient(socketPath string) *Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConns:          32,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	return &Client{
		socketPath: socketPath,
		metaClient: &http.Client{
			Transport: transport,
			Timeout:   60 * time.Second,
		},
		streamClient: &http.Client{
			Transport: transport,
			Timeout:   0, // unbounded for large uploads and tree exports; governed by ctx
		},
	}
}

func (c *Client) SocketPath() string { return c.socketPath }

func (c *Client) endpoint(path string) string {
	return "http://unix" + path
}

func (c *Client) instanceEndpoint(instanceID, op string) string {
	base := "/v1/instances/" + neturl.PathEscape(instanceID)
	if op != "" {
		return base + "/" + op
	}
	return base
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody, respBody any) error {
	var body io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint(path), body)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.metaClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return decodeErrorResponse(resp)
	}
	if respBody == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(respBody)
}

func decodeErrorResponse(resp *http.Response) error {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err == nil {
		var env errorEnvelope
		if json.Unmarshal(raw, &env) == nil && strings.TrimSpace(env.Error.Message) != "" {
			env.Error.HTTPStatus = resp.StatusCode
			return &env.Error
		}
	}
	msg := strings.TrimSpace(string(raw))
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &PluginError{
		Code:       ErrCodeInternal,
		Message:    msg,
		HTTPStatus: resp.StatusCode,
	}
}

func (c *Client) Health(ctx context.Context) (*HealthResponse, error) {
	var out HealthResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/health", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Manifest(ctx context.Context) (*Manifest, error) {
	var out Manifest
	if err := c.doJSON(ctx, http.MethodGet, "/v1/manifest", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) UpsertInstance(ctx context.Context, cfg InstanceConfig) error {
	return c.doJSON(ctx, http.MethodPut, c.instanceEndpoint(cfg.ID, ""), cfg, nil)
}

func (c *Client) DeleteInstance(ctx context.Context, instanceID string) error {
	return c.doJSON(ctx, http.MethodDelete, c.instanceEndpoint(instanceID, ""), nil, nil)
}

func (c *Client) TestInstance(ctx context.Context, instanceID string) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "test"), map[string]any{}, nil)
}

func (c *Client) List(ctx context.Context, instanceID, dirRef string) ([]Entry, error) {
	var resp entriesResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "list"), dirRefRequest{DirRef: dirRef}, &resp); err != nil {
		return nil, err
	}
	return resp.Entries, nil
}

func (c *Client) StatByPath(ctx context.Context, instanceID, cleanPath string) (*Entry, error) {
	var resp entryResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "stat-path"), pathRequest{Path: cleanPath}, &resp); err != nil {
		return nil, err
	}
	return resp.Entry, nil
}

func (c *Client) StatByID(ctx context.Context, instanceID, id string) (*Entry, error) {
	var resp entryResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "stat-id"), dirRefRequest{DirRef: id}, &resp); err != nil {
		return nil, err
	}
	return resp.Entry, nil
}

func (c *Client) MakeDir(ctx context.Context, instanceID, parentRef, dirName string) (*Entry, error) {
	var resp entryResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "mkdir"), makeDirRequest{ParentRef: parentRef, DirName: dirName}, &resp); err != nil {
		return nil, err
	}
	return resp.Entry, nil
}

func (c *Client) Move(ctx context.Context, instanceID, dstDirRef string, refs ...string) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "move"), transferRequest{DstDirRef: dstDirRef, Refs: refs}, nil)
}

func (c *Client) Copy(ctx context.Context, instanceID, dstDirRef string, refs ...string) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "copy"), transferRequest{DstDirRef: dstDirRef, Refs: refs}, nil)
}

func (c *Client) Rename(ctx context.Context, instanceID, ref, newName string) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "rename"), renameRequest{Ref: ref, NewName: newName}, nil)
}

func (c *Client) Delete(ctx context.Context, instanceID string, refs ...string) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "delete"), deleteRequest{Refs: refs}, nil)
}

func (c *Client) Search(ctx context.Context, instanceID, keyword, dirRef string) ([]Entry, error) {
	var resp entriesResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "search"), searchRequest{Keyword: keyword, DirRef: dirRef}, &resp); err != nil {
		return nil, err
	}
	return resp.Entries, nil
}

func (c *Client) GetSpaceInfo(ctx context.Context, instanceID string) (*SpaceInfo, error) {
	var resp SpaceInfo
	if err := c.doJSON(ctx, http.MethodGet, c.instanceEndpoint(instanceID, "space"), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) ResolveStream(ctx context.Context, instanceID, ref, userAgent string) (*StreamResolution, error) {
	var resp StreamResolution
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "stream/resolve"), resolveStreamRequest{
		Ref:       ref,
		UserAgent: userAgent,
	}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) ExportTreeEntries(ctx context.Context, instanceID, dirRef, rootPath string, timeout time.Duration) ([]Entry, error) {
	rawReq, err := json.Marshal(exportTreeRequest{
		DirRef:    dirRef,
		RootPath:  rootPath,
		TimeoutMs: timeout.Milliseconds(),
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(c.instanceEndpoint(instanceID, "export-tree")), bytes.NewReader(rawReq))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.streamClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, decodeErrorResponse(resp)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), 16<<20)
	var out []Entry
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var frame exportTreeFrame
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			return nil, fmt.Errorf("decode export-tree frame: %w", err)
		}
		if frame.Error != nil {
			return nil, frame.Error
		}
		if frame.Entry != nil {
			out = append(out, *frame.Entry)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) UploadStream(ctx context.Context, instanceID, dstDirRef, fileName string, fileSize int64, reader io.Reader) error {
	q := neturl.Values{}
	q.Set("dir_ref", dstDirRef)
	q.Set("file_name", fileName)
	if fileSize >= 0 {
		q.Set("file_size", strconv.FormatInt(fileSize, 10))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.endpoint(c.instanceEndpoint(instanceID, "upload"))+"?"+q.Encode(), reader)
	if err != nil {
		return err
	}
	if fileSize >= 0 {
		req.ContentLength = fileSize
	}
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := c.streamClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return decodeErrorResponse(resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}
