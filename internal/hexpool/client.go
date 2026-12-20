package hexpool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

// GatewayClient talks to a remote HexPool gateway server over HTTPS/HTTP.
type GatewayClient struct {
	baseURL    string
	nodeToken  string
	httpClient *http.Client
}

// GatewayHTTPStatusError represents a non-2xx HTTP response returned by the HexPool gateway.
type GatewayHTTPStatusError struct {
	Path       string
	StatusCode int
	Message    string
}

func (e *GatewayHTTPStatusError) Error() string {
	msg := SanitizeGatewayHTTPMessage(e.StatusCode, e.Message)
	if strings.Contains(msg, fmt.Sprintf("HTTP %d", e.StatusCode)) {
		return msg
	}
	return fmt.Sprintf("HexPool 网关异常（HTTP %d）：%s", e.StatusCode, msg)
}

func NewGatewayClient(baseURL, nodeToken string, client *http.Client) *GatewayClient {
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	return &GatewayClient{
		baseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		nodeToken:  strings.TrimSpace(nodeToken),
		httpClient: client,
	}
}

func (c *GatewayClient) doJSON(ctx context.Context, method, path string, reqBody any, respOut any, withAuth bool) error {
	if c.baseURL == "" {
		return fmt.Errorf("hexpool pool_url 未配置")
	}
	var reader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if withAuth {
		if c.nodeToken == "" {
			return fmt.Errorf("hexpool node_token 未配置")
		}
		req.Header.Set("Authorization", "Bearer "+c.nodeToken)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var errObj struct {
			Error    string `json:"error"`
			ErrorMsg string `json:"error_msg"`
		}
		_ = json.Unmarshal(body, &errObj)
		msg := strings.TrimSpace(errObj.Error)
		if msg == "" {
			msg = strings.TrimSpace(errObj.ErrorMsg)
		}
		if msg == "" {
			msg = strings.TrimSpace(string(body))
		}
		return &GatewayHTTPStatusError{
			Path:       path,
			StatusCode: resp.StatusCode,
			Message:    SanitizeGatewayHTTPMessage(resp.StatusCode, msg),
		}
	}
	if respOut != nil && len(body) > 0 {
		if err := json.Unmarshal(body, respOut); err != nil {
			return fmt.Errorf("decode %s response: %w", path, err)
		}
	}
	return nil
}

func (c *GatewayClient) ApplyNode(ctx context.Context, req hexpoolproto.ApplyNodeRequest) (*hexpoolproto.ApplyNodeResponse, error) {
	var out hexpoolproto.ApplyNodeResponse
	if err := c.doJSON(ctx, http.MethodPost, "/hexpool/v1/nodes/apply", req, &out, false); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *GatewayClient) CheckApplyStatus(ctx context.Context, req hexpoolproto.ApplyStatusRequest) (*hexpoolproto.ApplyStatusResponse, error) {
	var out hexpoolproto.ApplyStatusResponse
	if err := c.doJSON(ctx, http.MethodPost, "/hexpool/v1/nodes/apply-status", req, &out, false); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *GatewayClient) RegisterNode(ctx context.Context, req hexpoolproto.RegisterNodeRequest) (*hexpoolproto.RegisterNodeResponse, error) {
	var out hexpoolproto.RegisterNodeResponse
	if err := c.doJSON(ctx, http.MethodPost, "/hexpool/v1/nodes/register", req, &out, false); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *GatewayClient) BatchUpsert(ctx context.Context, items []hexpoolproto.ResourceMetadata) (*hexpoolproto.BatchUpsertResponse, error) {
	var out hexpoolproto.BatchUpsertResponse
	if err := c.doJSON(ctx, http.MethodPost, "/hexpool/v1/resources/batch-upsert", hexpoolproto.BatchUpsertRequest{Items: items}, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *GatewayClient) BatchDelete(ctx context.Context, sha1s []string) (*hexpoolproto.BatchDeleteResponse, error) {
	var out hexpoolproto.BatchDeleteResponse
	if err := c.doJSON(ctx, http.MethodPost, "/hexpool/v1/resources/batch-delete", hexpoolproto.BatchDeleteRequest{SHA1s: sha1s}, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

type BrowseQuery struct {
	Q          string
	TMDBID     int
	MediaType  string
	OnlineOnly bool
	Page       int
	PageSize   int
}

func (c *GatewayClient) BrowseResources(ctx context.Context, q BrowseQuery) (*hexpoolproto.ResourceListResponse, error) {
	vals := url.Values{}
	if strings.TrimSpace(q.Q) != "" {
		vals.Set("q", strings.TrimSpace(q.Q))
	}
	if q.TMDBID > 0 {
		vals.Set("tmdb_id", strconv.Itoa(q.TMDBID))
	}
	if strings.TrimSpace(q.MediaType) != "" {
		vals.Set("media_type", strings.TrimSpace(q.MediaType))
	}
	if q.OnlineOnly {
		vals.Set("online_only", "true")
	}
	if q.Page > 0 {
		vals.Set("page", strconv.Itoa(q.Page))
	}
	if q.PageSize > 0 {
		vals.Set("page_size", strconv.Itoa(q.PageSize))
	}
	path := "/hexpool/v1/resources"
	if enc := vals.Encode(); enc != "" {
		path += "?" + enc
	}
	var out hexpoolproto.ResourceListResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *GatewayClient) RequestChallenge(ctx context.Context, req hexpoolproto.ChallengeRequest) (*hexpoolproto.ChallengeResponse, error) {
	var out hexpoolproto.ChallengeResponse
	if err := c.doJSON(ctx, http.MethodPost, "/hexpool/v1/challenge", req, &out, true); err != nil {
		return nil, err
	}
	return &out, nil
}
