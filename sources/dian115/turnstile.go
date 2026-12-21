package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	defaultTurnstileTimeoutSec = 60
	minTurnstileTimeoutSec     = 15
	maxTurnstileTimeoutSec     = 120
	turnstileTaskType          = "TurnstileTaskProxyless"
	maxTurnstileResponseBytes  = 1 << 20 // 1 MiB
)

// turnstileTaskPollInterval is a var so tests can shorten the polling interval.
var turnstileTaskPollInterval = 3 * time.Second

// turnstileSolver 对接外部 Turnstile 求解网关：
//   - 同步形态：POST /solve（可选 X-API-Key 头），直接返回 {"token": "..."}
//   - 任务形态：POST /createTask -> 轮询 POST /getTaskResult（YesCaptcha / CapSolver 约定）
//
// 与 MoviePilot 插件使用的外部求解网关协议兼容，例如自建 Turnstile 求解服务、
// YesCaptcha、CapSolver；FlareSolverr/Byparr 只处理页面级质询、不支持铸造 Turnstile token。
type turnstileSolver struct {
	endpoint   string
	apiKey     string
	httpClient *http.Client
}

func newTurnstileSolver(endpoint, apiKey string) *turnstileSolver {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	return &turnstileSolver{
		endpoint:   endpoint,
		apiKey:     strings.TrimSpace(apiKey),
		httpClient: &http.Client{},
	}
}

func (s *turnstileSolver) configured() bool {
	return s != nil && s.endpoint != ""
}

// Solve 通过求解网关铸造一次 Turnstile token。会先尝试同步 /solve，失败后再走
// /createTask + /getTaskResult 任务形态。
func (s *turnstileSolver) Solve(ctx context.Context, pageURL, siteKey, action string, timeout time.Duration) (string, error) {
	if !s.configured() {
		return "", fmt.Errorf("未配置 Turnstile 求解服务")
	}
	if strings.TrimSpace(pageURL) == "" {
		return "", fmt.Errorf("缺少 Turnstile pageURL")
	}
	if strings.TrimSpace(siteKey) == "" {
		return "", fmt.Errorf("缺少 Turnstile siteKey")
	}
	budget := timeout
	if budget <= 0 {
		budget = defaultTurnstileTimeoutSec * time.Second
	}
	if min := minTurnstileTimeoutSec * time.Second; budget < min {
		budget = min
	}
	if max := maxTurnstileTimeoutSec * time.Second; budget > max {
		budget = max
	}
	solveCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	var syncErr error
	if token, err := s.solveSync(solveCtx, pageURL, siteKey, action, budget); err == nil && token != "" {
		return token, nil
	} else {
		syncErr = err
	}

	token, taskErr := s.solveTask(solveCtx, pageURL, siteKey, action)
	if taskErr == nil && token != "" {
		return token, nil
	}
	switch {
	case syncErr != nil && taskErr != nil:
		return "", fmt.Errorf("/solve: %v；/createTask: %v", syncErr, taskErr)
	case taskErr != nil:
		return "", taskErr
	case syncErr != nil:
		return "", syncErr
	default:
		return "", fmt.Errorf("求解服务未返回 Turnstile token")
	}
}

func (s *turnstileSolver) solveSync(ctx context.Context, pageURL, siteKey, action string, timeout time.Duration) (string, error) {
	payload := map[string]any{
		"url":     pageURL,
		"sitekey": siteKey,
		"timeout": int(timeout.Seconds()),
	}
	if strings.TrimSpace(action) != "" {
		payload["action"] = action
	}
	obj, _, err := s.doPost(ctx, "/solve", payload, true)
	if err != nil {
		return "", err
	}
	if token := turnstileTokenFromMap(obj); token != "" {
		return token, nil
	}
	detail := firstNonEmpty(
		turnstileFieldText(obj, "message"),
		turnstileFieldText(obj, "code"),
		turnstileFieldText(obj, "status"),
		turnstileFieldText(obj, "errorDescription"),
		turnstileFieldText(obj, "detail"),
	)
	if detail != "" {
		return "", fmt.Errorf("/solve 未返回 token：%s", detail)
	}
	return "", fmt.Errorf("/solve 未返回 token")
}

func (s *turnstileSolver) solveTask(ctx context.Context, pageURL, siteKey, action string) (string, error) {
	task := map[string]any{
		"type":       turnstileTaskType,
		"websiteURL": pageURL,
		"websiteKey": siteKey,
	}
	if strings.TrimSpace(action) != "" {
		task["action"] = action
	}
	created, _, err := s.doPost(ctx, "/createTask", map[string]any{
		"clientKey": s.apiKey,
		"task":      task,
	}, false)
	if err != nil {
		return "", err
	}
	taskID := firstNonEmpty(turnstileFieldText(created, "taskId"), turnstileFieldText(created, "task_id"))
	if taskID == "" {
		detail := firstNonEmpty(
			turnstileFieldText(created, "errorDescription"),
			turnstileFieldText(created, "errorCode"),
			turnstileFieldText(created, "message"),
			turnstileFieldText(created, "status"),
		)
		if detail != "" {
			return "", fmt.Errorf("/createTask 未返回 taskId：%s", detail)
		}
		return "", fmt.Errorf("/createTask 未返回 taskId")
	}

	ticker := time.NewTicker(turnstileTaskPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("等待 Turnstile 求解超时：%v", ctx.Err())
		case <-ticker.C:
		}
		result, _, err := s.doPost(ctx, "/getTaskResult", map[string]any{
			"clientKey": s.apiKey,
			"taskId":    taskID,
		}, false)
		if err != nil {
			if ctx.Err() != nil {
				return "", fmt.Errorf("等待 Turnstile 求解超时：%v", ctx.Err())
			}
			// 任务已创建，单次查询失败继续轮询直到超时。
			continue
		}
		status := strings.ToLower(strings.TrimSpace(turnstileFieldText(result, "status")))
		if status == "ready" {
			if token := turnstileTaskToken(result); token != "" {
				return token, nil
			}
			return "", fmt.Errorf("求解任务完成但未返回 token")
		}
		if turnstileNonZero(result["errorId"]) || status == "error" || status == "failed" {
			detail := firstNonEmpty(
				turnstileFieldText(result, "errorDescription"),
				turnstileFieldText(result, "errorCode"),
				turnstileFieldText(result, "message"),
				status,
			)
			if detail == "" {
				detail = "未知错误"
			}
			return "", fmt.Errorf("Turnstile 求解任务失败：%s", detail)
		}
	}
}

func (s *turnstileSolver) doPost(ctx context.Context, path string, payload any, apiKeyHeader bool) (map[string]any, int, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint+path, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if apiKeyHeader && s.apiKey != "" {
		req.Header.Set("X-API-Key", s.apiKey)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTurnstileResponseBytes))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		snippet := truncateBodySnippet(raw, 200)
		return nil, resp.StatusCode, fmt.Errorf("HTTP %d 响应不是 JSON：%s", resp.StatusCode, snippet)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := firstNonEmpty(
			turnstileFieldText(obj, "message"),
			turnstileFieldText(obj, "errorDescription"),
			turnstileFieldText(obj, "errorCode"),
			turnstileFieldText(obj, "detail"),
			turnstileFieldText(obj, "code"),
			fmt.Sprintf("HTTP %d", resp.StatusCode),
		)
		return obj, resp.StatusCode, fmt.Errorf("%s", detail)
	}
	return obj, resp.StatusCode, nil
}

func turnstileTaskToken(obj map[string]any) string {
	if obj == nil {
		return ""
	}
	if sol, ok := obj["solution"]; ok {
		switch s := sol.(type) {
		case string:
			if token := strings.TrimSpace(s); token != "" {
				return token
			}
		case map[string]any:
			if token := firstNonEmpty(turnstileFieldText(s, "token"), turnstileFieldText(s, "gRecaptchaResponse")); token != "" {
				return token
			}
		}
	}
	if data, ok := obj["data"].(map[string]any); ok {
		if token := turnstileTaskToken(data); token != "" {
			return token
		}
	}
	return turnstileTokenFromMap(obj)
}

func turnstileTokenFromMap(obj map[string]any) string {
	if obj == nil {
		return ""
	}
	if token := firstNonEmpty(turnstileFieldText(obj, "token"), turnstileFieldText(obj, "gRecaptchaResponse")); token != "" {
		return token
	}
	if data, ok := obj["data"].(map[string]any); ok {
		if token := firstNonEmpty(turnstileFieldText(data, "token"), turnstileFieldText(data, "gRecaptchaResponse")); token != "" {
			return token
		}
	}
	return ""
}

func turnstileFieldText(obj map[string]any, key string) string {
	if obj == nil {
		return ""
	}
	return turnstileStringValue(obj[key])
}

func turnstileStringValue(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case json.Number:
		return strings.TrimSpace(t.String())
	case float64:
		return strings.TrimSpace(strconv.FormatFloat(t, 'f', -1, 64))
	case float32:
		return strings.TrimSpace(strconv.FormatFloat(float64(t), 'f', -1, 32))
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case bool:
		if t {
			return "true"
		}
		return "false"
	default:
		return ""
	}
}

func turnstileNonZero(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case string:
		s := strings.TrimSpace(t)
		return s != "" && s != "0" && strings.ToLower(s) != "false"
	case float64:
		return t != 0
	case int:
		return t != 0
	case int64:
		return t != 0
	case bool:
		return t
	default:
		return false
	}
}
