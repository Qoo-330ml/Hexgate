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
	socketPath      string
	metaTransport   *http.Transport
	streamTransport *http.Transport
	metaClient      *http.Client
	streamClient    *http.Client
}

// NewClient constructs a UDS RPC client targeting socketPath.
func NewClient(socketPath string) *Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	dialUnix := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", socketPath)
	}
	metaTransport := &http.Transport{
		DialContext:           dialUnix,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	streamTransport := &http.Transport{
		DialContext:           dialUnix,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: 0, // unbounded: governed by request ctx for large uploads, tree exports, and long actions
	}
	return &Client{
		socketPath:      socketPath,
		metaTransport:   metaTransport,
		streamTransport: streamTransport,
		metaClient: &http.Client{
			Transport: metaTransport,
			Timeout:   60 * time.Second,
		},
		streamClient: &http.Client{
			Transport: streamTransport,
			Timeout:   0, // unbounded for large uploads, tree exports, and long actions; governed by ctx
		},
	}
}

// CloseIdleConnections releases pooled idle UDS connections held by this client.
func (c *Client) CloseIdleConnections() {
	if c == nil {
		return
	}
	if c.metaTransport != nil {
		c.metaTransport.CloseIdleConnections()
	}
	if c.streamTransport != nil {
		c.streamTransport.CloseIdleConnections()
	}
}

// Close closes idle connections held by this client.
func (c *Client) Close() error {
	c.CloseIdleConnections()
	return nil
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
	return c.doJSONWithClient(ctx, c.metaClient, method, path, reqBody, respBody)
}

func (c *Client) doJSONLong(ctx context.Context, method, path string, reqBody, respBody any) error {
	return c.doJSONWithClient(ctx, c.streamClient, method, path, reqBody, respBody)
}

func (c *Client) doJSONWithClient(ctx context.Context, cli *http.Client, method, path string, reqBody, respBody any) error {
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
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return decodeErrorResponse(resp)
	}
	if respBody == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil
	}
	err = json.NewDecoder(resp.Body).Decode(respBody)
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return err
}

func decodeErrorResponse(resp *http.Response) error {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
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
	return c.ResolveStreamWithContext(ctx, instanceID, StreamRequest{
		InstanceID: instanceID,
		Ref:        ref,
		UserAgent:  userAgent,
	})
}

func (c *Client) ResolveStreamWithContext(ctx context.Context, instanceID string, req StreamRequest) (*StreamResolution, error) {
	var resp StreamResolution
	req.InstanceID = instanceID
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "stream/resolve"), req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SyncStreamPool pushes pool-wide playback configuration and instances to a plugin supporting StreamPoolPlugin.
func (c *Client) SyncStreamPool(ctx context.Context, cfg StreamPoolConfig) error {
	return c.doJSON(ctx, http.MethodPut, "/v1/stream/config", cfg, nil)
}

// ResolvePoolStream resolves a stream via plugin-level pool routing with anonymous playback context.
func (c *Client) ResolvePoolStream(ctx context.Context, req StreamRequest) (*StreamResolution, error) {
	var resp StreamResolution
	if err := c.doJSON(ctx, http.MethodPost, "/v1/stream/resolve", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// InvalidateStreamCache invalidates cached download links held by a stream pool plugin.
func (c *Client) InvalidateStreamCache(ctx context.Context, req StreamInvalidateRequest) (*StreamInvalidateResponse, error) {
	var resp StreamInvalidateResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/stream/invalidate", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// TouchStreamLease registers or extends a playback lease hint inside a stream pool plugin.
func (c *Client) TouchStreamLease(ctx context.Context, req StreamLeaseRequest) (*StreamLeaseResponse, error) {
	var resp StreamLeaseResponse
	if err := c.doJSON(ctx, http.MethodPost, "/v1/stream/lease/touch", req, &resp); err != nil {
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
		rawLine := bytes.TrimSpace(scanner.Bytes())
		if len(rawLine) == 0 {
			continue
		}
		var frame exportTreeFrame
		if err := json.Unmarshal(rawLine, &frame); err != nil {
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

// StartAuthFlow initiates a manifest-declared interactive auth flow on the plugin.
func (c *Client) StartAuthFlow(ctx context.Context, flowID string, params map[string]any) (*AuthStartResponse, error) {
	var resp AuthStartResponse
	path := "/v1/auth/" + neturl.PathEscape(flowID) + "/start"
	if err := c.doJSON(ctx, http.MethodPost, path, AuthStartRequest{Params: params}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// PollAuthFlow queries the status of an initiated auth flow session.
func (c *Client) PollAuthFlow(ctx context.Context, flowID, sessionID string) (*AuthStatusResponse, error) {
	var resp AuthStatusResponse
	q := neturl.Values{}
	q.Set("session_id", sessionID)
	path := "/v1/auth/" + neturl.PathEscape(flowID) + "/status?" + q.Encode()
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ExecuteAction runs a manifest-declared custom action on a configured plugin instance.
func (c *Client) ExecuteAction(ctx context.Context, instanceID, actionID string, params map[string]any) (*ActionResponse, error) {
	var resp ActionResponse
	path := c.instanceEndpoint(instanceID, "actions/"+neturl.PathEscape(actionID))
	if err := c.doJSON(ctx, http.MethodPost, path, ActionRequest{Params: params}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ExecuteActionLong runs a potentially long-running custom action (such as local file upload,
// SHA1 hashing, or recursive walk) without the 60s metadata timeout, governed by ctx.
func (c *Client) ExecuteActionLong(ctx context.Context, instanceID, actionID string, params map[string]any) (*ActionResponse, error) {
	var resp ActionResponse
	path := c.instanceEndpoint(instanceID, "actions/"+neturl.PathEscape(actionID))
	if err := c.doJSONLong(ctx, http.MethodPost, path, ActionRequest{Params: params}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ExecuteActionInto runs a custom action and decodes the JSON envelope directly into out,
// avoiding intermediate map[string]any allocations and double JSON round-trips.
func (c *Client) ExecuteActionInto(ctx context.Context, instanceID, actionID string, params map[string]any, out any) error {
	path := c.instanceEndpoint(instanceID, "actions/"+neturl.PathEscape(actionID))
	return c.doJSON(ctx, http.MethodPost, path, ActionRequest{Params: params}, out)
}

// ExecuteActionLongInto runs a long-running custom action and decodes the JSON envelope directly into out.
func (c *Client) ExecuteActionLongInto(ctx context.Context, instanceID, actionID string, params map[string]any, out any) error {
	path := c.instanceEndpoint(instanceID, "actions/"+neturl.PathEscape(actionID))
	return c.doJSONLong(ctx, http.MethodPost, path, ActionRequest{Params: params}, out)
}

// ExecutePluginAction runs a plugin-wide action (not bound to a specific configured instance).
func (c *Client) ExecutePluginAction(ctx context.Context, actionID string, params map[string]any) (*ActionResponse, error) {
	var resp ActionResponse
	path := "/v1/actions/" + neturl.PathEscape(actionID)
	if err := c.doJSON(ctx, http.MethodPost, path, ActionRequest{Params: params}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetFormOptions queries dynamic select/multiselect options for a declared schema field.
func (c *Client) GetFormOptions(ctx context.Context, req FormOptionsRequest) (*FormOptionsResponse, error) {
	var resp FormOptionsResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/form-options", req, &resp)
	if err == nil {
		if resp.FieldKey == "" {
			resp.FieldKey = req.FieldKey
		}
		if resp.Options == nil {
			resp.Options = []SchemaOption{}
		}
		return &resp, nil
	}
	if hasErrorCode(err, ErrCodeNotFound) || hasErrorCode(err, ErrCodeUnsupported) {
		actResp, actErr := c.ExecutePluginAction(ctx, "form_options", map[string]any{
			"field_key":      req.FieldKey,
			"instance_id":    req.InstanceID,
			"current_values": req.CurrentValues,
			"query":          req.Query,
		})
		if actErr == nil {
			return ParseOptionsFromActionResponse(req.FieldKey, actResp), nil
		}
	}
	return nil, err
}

// FetchUIAsset retrieves a static UI asset exposed by a plugin implementing UIAssetProvider.
func (c *Client) FetchUIAsset(ctx context.Context, assetPath string) (*UIAsset, error) {
	cleanPath, err := SanitizeUIAssetPath(assetPath, "index.html")
	if err != nil {
		return nil, err
	}
	parts := strings.Split(cleanPath, "/")
	for i, part := range parts {
		parts[i] = neturl.PathEscape(part)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("/v1/ui-assets/"+strings.Join(parts, "/")), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.metaClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, decodeErrorResponse(resp)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxUIAssetBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxUIAssetBytes {
		return nil, NewError(ErrCodeBadRequest, "ui asset exceeds size limit (%d bytes)", MaxUIAssetBytes)
	}
	return &UIAsset{
		ContentType: resp.Header.Get("Content-Type"),
		Data:        data,
	}, nil
}

// SearchSources queries a source plugin instance for matching candidate items.
func (c *Client) SearchSources(ctx context.Context, instanceID string, req SourceSearchRequest) (*SourceItemsResponse, error) {
	var resp SourceItemsResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "source/search"), req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// FetchSourceFeed fetches recent candidate items from a passive feed source instance.
func (c *Client) FetchSourceFeed(ctx context.Context, instanceID string, req SourceFeedRequest) (*SourceItemsResponse, error) {
	var resp SourceItemsResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "source/feed"), req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetSourceDetail hydrates detail metadata for a candidate item.
func (c *Client) GetSourceDetail(ctx context.Context, instanceID string, req SourceDetailRequest) (*SourceItem, error) {
	var resp struct {
		Item *SourceItem `json:"item"`
	}
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "source/detail"), req, &resp); err != nil {
		return nil, err
	}
	return resp.Item, nil
}

// FetchSourcePayload retrieves a binary payload (such as .torrent bytes) from a source instance.
func (c *Client) FetchSourcePayload(ctx context.Context, instanceID string, req SourcePayloadRequest) (*SourcePayloadResponse, error) {
	var resp SourcePayloadResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "source/payload"), req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DiagnoseSource runs a one-shot non-destructive health check on a source instance.
func (c *Client) DiagnoseSource(ctx context.Context, instanceID string) (*SourceDiagnoseResponse, error) {
	var resp SourceDiagnoseResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "source/diagnose"), map[string]any{}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetDownloaderStatus queries version, connectivity, and free space of a downloader instance.
func (c *Client) GetDownloaderStatus(ctx context.Context, instanceID string) (*DownloaderStatusResponse, error) {
	var resp DownloaderStatusResponse
	if err := c.doJSON(ctx, http.MethodGet, c.instanceEndpoint(instanceID, "downloader/status"), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SubmitDownload submits a torrent or magnet to a downloader instance.
func (c *Client) SubmitDownload(ctx context.Context, instanceID string, req DownloaderSubmitRequest) (*DownloaderSubmitResponse, error) {
	var resp DownloaderSubmitResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/submit"), req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetDownloaderTorrent queries a single torrent task by info_hash (returns nil when absent).
func (c *Client) GetDownloaderTorrent(ctx context.Context, instanceID string, req DownloaderGetRequest) (*DownloaderTask, error) {
	var resp struct {
		Task *DownloaderTask `json:"task"`
	}
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/get"), req, &resp); err != nil {
		return nil, err
	}
	return resp.Task, nil
}

// ListDownloaderTasks lists tasks from a downloader instance.
func (c *Client) ListDownloaderTasks(ctx context.Context, instanceID string, req DownloaderListRequest) (*DownloaderListResponse, error) {
	var resp DownloaderListResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/list"), req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SetDownloaderFileSelection updates selected file indices for a torrent task.
func (c *Client) SetDownloaderFileSelection(ctx context.Context, instanceID string, req DownloaderSelectFilesRequest) (*DownloaderSelectFilesResponse, error) {
	var resp DownloaderSelectFilesResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/select-files"), req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ResumeDownloaderTask resumes a paused torrent task.
func (c *Client) ResumeDownloaderTask(ctx context.Context, instanceID, infoHash string) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/resume"), DownloaderHashRequest{InfoHash: infoHash}, nil)
}

// RecheckDownloaderTask triggers a local hash recheck on a torrent task.
func (c *Client) RecheckDownloaderTask(ctx context.Context, instanceID, infoHash string) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/recheck"), DownloaderHashRequest{InfoHash: infoHash}, nil)
}

// MoveDownloaderTask moves a torrent task to a new save_path.
func (c *Client) MoveDownloaderTask(ctx context.Context, instanceID, infoHash, savePath string) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/move"), DownloaderMoveRequest{InfoHash: infoHash, SavePath: savePath}, nil)
}

// DeleteDownloaderTasks deletes one or more torrent tasks.
func (c *Client) DeleteDownloaderTasks(ctx context.Context, instanceID string, req DownloaderDeleteRequest) (*DownloaderDeleteResponse, error) {
	var resp DownloaderDeleteResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/delete"), req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetDownloaderLimits reads global speed and queue limits from a downloader instance.
func (c *Client) GetDownloaderLimits(ctx context.Context, instanceID string) (*DownloaderLimits, error) {
	var resp DownloaderLimits
	if err := c.doJSON(ctx, http.MethodGet, c.instanceEndpoint(instanceID, "downloader/limits"), nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SetDownloaderLimits updates global speed and queue limits on a downloader instance.
func (c *Client) SetDownloaderLimits(ctx context.Context, instanceID string, req DownloaderLimits) (*DownloaderLimits, error) {
	var resp DownloaderLimits
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/limits"), req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// PauseDownloaderTasks pauses one or more torrent tasks.
func (c *Client) PauseDownloaderTasks(ctx context.Context, instanceID string, hashes []string) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/pause"), DownloaderHashesRequest{Hashes: hashes}, nil)
}

// ResumeDownloaderTasks resumes one or more torrent tasks.
func (c *Client) ResumeDownloaderTasks(ctx context.Context, instanceID string, hashes []string) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/resume-batch"), DownloaderHashesRequest{Hashes: hashes}, nil)
}

// ReannounceDownloaderTasks triggers tracker reannounce on one or more torrent tasks.
func (c *Client) ReannounceDownloaderTasks(ctx context.Context, instanceID string, hashes []string) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/reannounce"), DownloaderHashesRequest{Hashes: hashes}, nil)
}

// SetDownloaderCategory updates category on one or more torrent tasks.
func (c *Client) SetDownloaderCategory(ctx context.Context, instanceID string, req DownloaderSetCategoryRequest) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/category"), req, nil)
}

// UpdateDownloaderTags updates tags on one or more torrent tasks.
func (c *Client) UpdateDownloaderTags(ctx context.Context, instanceID string, req DownloaderTagsRequest) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/tags"), req, nil)
}

// SetDownloaderTaskLimits updates per-torrent speed limits on one or more torrent tasks.
func (c *Client) SetDownloaderTaskLimits(ctx context.Context, instanceID string, req DownloaderTaskLimitsRequest) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/task-limits"), req, nil)
}

// SetDownloaderTaskOptions toggles per-torrent strategy options on one or more torrent tasks.
func (c *Client) SetDownloaderTaskOptions(ctx context.Context, instanceID string, req DownloaderTaskOptionsRequest) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/task-options"), req, nil)
}

// SetDownloaderQueuePosition adjusts queue priority/position on one or more torrent tasks.
func (c *Client) SetDownloaderQueuePosition(ctx context.Context, instanceID string, req DownloaderQueueRequest) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/queue"), req, nil)
}

// SetDownloaderShareLimits updates per-torrent ratio and seeding time limits.
func (c *Client) SetDownloaderShareLimits(ctx context.Context, instanceID string, req DownloaderShareLimitsRequest) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/share-limits"), req, nil)
}

// ManageDownloaderTrackers adds, edits, or removes trackers on a torrent task.
func (c *Client) ManageDownloaderTrackers(ctx context.Context, instanceID string, req DownloaderTrackersRequest) error {
	return c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/trackers"), req, nil)
}

// ReplaceDownloaderTrackers replaces a matching substring across tracker URLs on selected or all tasks.
func (c *Client) ReplaceDownloaderTrackers(ctx context.Context, instanceID string, req DownloaderReplaceTrackerRequest) (*DownloaderReplaceTrackerResponse, error) {
	var resp DownloaderReplaceTrackerResponse
	if err := c.doJSON(ctx, http.MethodPost, c.instanceEndpoint(instanceID, "downloader/trackers-replace"), req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}
