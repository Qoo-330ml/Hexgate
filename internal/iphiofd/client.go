package iphiofd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type IpLookupResult struct {
	QueryIP   string `json:"query_ip"`
	ResultIP  string `json:"result_ip"`
	Isp       string `json:"isp"`
	Location  string `json:"location"`
	District  string `json:"district"`
	Street    string `json:"street"`
	Latitude  string `json:"latitude"`
	Longitude string `json:"longitude"`
	MyIP      string `json:"my_ip"`
}

type HiofdIpClient struct {
	APIURL     string
	ServiceID  string
	Key        string
	Pwd        string
	UserAgent  string
	HTTPClient *http.Client
}

type ClientOption func(*HiofdIpClient)

func WithUserAgent(ua string) ClientOption {
	return func(c *HiofdIpClient) { c.UserAgent = ua }
}

func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *HiofdIpClient) { c.HTTPClient = hc }
}

func NewHiofdIpClient(opts ...ClientOption) *HiofdIpClient {
	c := &HiofdIpClient{
		APIURL:    "https://toola.hiofd.com/router/rest",
		ServiceID: "IpQuery",
		Key:       "key11",
		Pwd:       "pwd11",
		UserAgent: "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36",
		HTTPClient: &http.Client{
			Timeout: 90 * time.Second,
		},
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

func validateIP(ip string) (string, error) {
	ip = strings.TrimSpace(ip)
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return "", fmt.Errorf("非法 IP 地址: %s", ip)
	}
	return ip, nil
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case float64:
		return strings.TrimSpace(strconv.FormatFloat(val, 'f', -1, 64))
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", val))
	}
}

func (c *HiofdIpClient) lookupOnce(ip string, timeoutSec int) (*IpLookupResult, error) {
	k, t, x, r := buildSecurityFields(c.ServiceID)

	payload := map[string]any{
		"body":      map[string]any{"input": map[string]string{"ip": ip}},
		"serviceId": c.ServiceID,
		"key":       c.Key,
		"pwd":       c.Pwd,
		"k":         k,
		"t":         t,
		"x":         x,
		"r":         r,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("JSON 编码失败: %w", err)
	}

	reqURL := fmt.Sprintf("%s?method=%s&r=%d", c.APIURL, c.ServiceID, time.Now().UnixMilli())
	req, err := http.NewRequest(http.MethodPost, reqURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("创建请求失败: %w", err)
	}

	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("Referer", "https://tool.hiofd.com/ip/")
	req.Header.Set("User-Agent", c.UserAgent)

	client := c.HTTPClient
	if timeoutSec > 0 {
		client = &http.Client{Timeout: time.Duration(timeoutSec) * time.Second}
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		snippet := string(bodyBytes)
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet)
	}

	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, fmt.Errorf("JSON 解码失败: %w", err)
	}

	resultCode, _ := data["resultCode"].(float64)
	if int(resultCode) != 0 {
		resultMsg, _ := data["resultMessage"].(string)
		return nil, fmt.Errorf("查询失败 resultCode=%.0f, resultMessage=%s", resultCode, resultMsg)
	}

	resultIP := strVal(data["ip"])
	if resultIP != "" && resultIP != ip {
		return nil, fmt.Errorf("查询结果校验失败：输入 %s，返回 resultIp=%s", ip, resultIP)
	}

	country := strVal(data["country"])
	province := strVal(data["province"])
	city := strVal(data["city"])

	var locationParts []string
	for _, s := range []string{country, province, city} {
		if s != "" {
			locationParts = append(locationParts, s)
		}
	}

	return &IpLookupResult{
		QueryIP:   ip,
		ResultIP:  resultIP,
		Isp:       strVal(data["isp"]),
		Location:  strings.Join(locationParts, " · "),
		District:  strVal(data["district"]),
		Street:    strVal(data["street"]),
		Latitude:  strVal(data["latitude"]),
		Longitude: strVal(data["longitude"]),
	}, nil
}

type lookupConfig struct {
	timeoutSec int
	retries    int
	retryDelay time.Duration
}

func defaultLookupConfig() lookupConfig {
	return lookupConfig{
		timeoutSec: 90,
		retries:    3,
		retryDelay: time.Second,
	}
}

type LookupOption func(*lookupConfig)

func WithTimeout(sec int) LookupOption {
	return func(c *lookupConfig) { c.timeoutSec = sec }
}

func WithRetries(n int) LookupOption {
	return func(c *lookupConfig) { c.retries = n }
}

func WithRetryDelay(d time.Duration) LookupOption {
	return func(c *lookupConfig) { c.retryDelay = d }
}

func (c *HiofdIpClient) Lookup(ip string, opts ...LookupOption) (*IpLookupResult, error) {
	ip, err := validateIP(ip)
	if err != nil {
		return nil, err
	}

	cfg := defaultLookupConfig()
	for _, opt := range opts {
		opt(&cfg)
	}

	retries := cfg.retries
	if retries < 1 {
		retries = 1
	}

	var lastErr error
	for attempt := 1; attempt <= retries; attempt++ {
		result, err := c.lookupOnce(ip, cfg.timeoutSec)
		if err == nil {
			return result, nil
		}
		lastErr = err
		if attempt < retries {
			time.Sleep(cfg.retryDelay)
		}
	}

	return nil, fmt.Errorf("查询失败（已重试 %d 次）：%w", retries, lastErr)
}
