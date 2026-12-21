package subscription

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxAttemptFailureReasonRunes = 400

// compactFailureReason strips echoed raw JSON payloads (e.g. 115 offline responses
// echoing multi-line ed2k URLs), raw HTML error pages, and overly verbose tails
// before persisting to subscription_attempts.failure_reason.
func compactFailureReason(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}

	if cleaned, ok := extractCompactJSONError(trimmed); ok {
		return truncateFailureRunes(cleaned, maxAttemptFailureReasonRunes)
	}

	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "<!doctype html") || strings.Contains(lower, "<html") || strings.Contains(lower, "<body") {
		if idx := strings.Index(lower, "<!doctype html"); idx >= 0 {
			prefix := strings.TrimSpace(strings.TrimRight(trimmed[:idx], ":： "))
			if prefix != "" {
				return truncateFailureRunes(prefix, maxAttemptFailureReasonRunes)
			}
		} else if idx := strings.Index(lower, "<html"); idx >= 0 {
			prefix := strings.TrimSpace(strings.TrimRight(trimmed[:idx], ":： "))
			if prefix != "" {
				return truncateFailureRunes(prefix, maxAttemptFailureReasonRunes)
			}
		}
		return "上游服务返回异常 HTML 页面"
	}

	return truncateFailureRunes(strings.Join(strings.Fields(trimmed), " "), maxAttemptFailureReasonRunes)
}

func extractCompactJSONError(raw string) (string, bool) {
	start := strings.IndexByte(raw, '{')
	end := strings.LastIndexByte(raw, '}')
	if start < 0 || end <= start {
		return "", false
	}

	var obj map[string]any
	if err := json.Unmarshal([]byte(raw[start:end+1]), &obj); err != nil || len(obj) == 0 {
		return "", false
	}

	msg := firstJSONString(obj, "error_msg", "error", "message", "msg")
	code := firstJSONInt(obj, "errcode", "errno", "code")
	if msg == "" {
		if items, ok := obj["result"].([]any); ok {
			for _, it := range items {
				m, ok := it.(map[string]any)
				if !ok {
					continue
				}
				if st, ok := m["state"].(bool); ok && st {
					continue
				}
				msg = firstJSONString(m, "error_msg", "error", "message", "msg")
				if code == 0 {
					code = firstJSONInt(m, "errcode", "errno", "code")
				}
				if msg != "" || code != 0 {
					break
				}
			}
		}
	}
	if msg == "" && code == 0 {
		return "", false
	}

	prefix := strings.TrimSpace(strings.TrimRight(raw[:start], ":： "))
	suffix := strings.TrimSpace(strings.TrimLeft(raw[end+1:], ":： "))

	var parts []string
	if prefix != "" {
		parts = append(parts, prefix)
	}
	core := strings.Join(strings.Fields(msg), " ")
	if core != "" && code != 0 && !strings.Contains(core, strconv.Itoa(code)) {
		core = fmt.Sprintf("%s（errcode %d）", core, code)
	} else if core == "" && code != 0 {
		core = fmt.Sprintf("errcode %d", code)
	}
	if core != "" {
		parts = append(parts, core)
	}
	if suffix != "" && !strings.Contains(strings.ToLower(core), strings.ToLower(suffix)) {
		// Drop redundant English sentinel when Chinese error_msg already covers it.
		if !(strings.EqualFold(suffix, "offline task existed") && (strings.Contains(core, "已存在") || strings.Contains(core, "已经存在"))) {
			parts = append(parts, suffix)
		}
	}
	return strings.Join(parts, ": "), true
}

func firstJSONString(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := obj[k]; ok {
			if s, ok := v.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func firstJSONInt(obj map[string]any, keys ...string) int {
	for _, k := range keys {
		v, ok := obj[k]
		if !ok || v == nil {
			continue
		}
		switch n := v.(type) {
		case float64:
			if int(n) != 0 {
				return int(n)
			}
		case int:
			if n != 0 {
				return n
			}
		case string:
			if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil && parsed != 0 {
				return parsed
			}
		}
	}
	return 0
}

func truncateFailureRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}
