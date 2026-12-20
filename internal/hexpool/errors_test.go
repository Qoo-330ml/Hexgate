package hexpool

import (
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

func TestSanitizeGatewayHTTPMessage(t *testing.T) {
	lucky504 := `<!DOCTYPE html>
	<html lang="zh">
	  <head><meta charset="utf-8"><title>Lucky Warning</title></head>
	  <body><center><h1>504 Gateway Timeout</h1></center></body>
	</html>`

	got := SanitizeGatewayHTTPMessage(504, lucky504)
	if strings.Contains(got, "<html") || strings.Contains(got, "Lucky") {
		t.Fatalf("expected HTML to be stripped, got %q", got)
	}
	if !strings.Contains(got, "超时") || !strings.Contains(got, "504") {
		t.Fatalf("expected concise 504 timeout message, got %q", got)
	}

	err := &GatewayHTTPStatusError{
		Path:       "/hexpool/v1/challenge",
		StatusCode: 504,
		Message:    lucky504,
	}
	if strings.Contains(err.Error(), "<html") || !strings.Contains(err.Error(), "HTTP 504") {
		t.Fatalf("unexpected GatewayHTTPStatusError.Error(): %q", err.Error())
	}
}

func TestFormatUserError(t *testing.T) {
	cases := []struct {
		name     string
		code     string
		msg      string
		contains string
	}{
		{
			name:     "hourly rate limit",
			code:     hexpoolproto.ErrCodeRateLimited,
			msg:      "hourly assist quota reached",
			contains: "本小时分享额度已用完",
		},
		{
			name:     "daily rate limit",
			code:     hexpoolproto.ErrCodeRateLimited,
			msg:      "daily assist quota reached",
			contains: "今日分享额度已用完",
		},
		{
			name:     "qps rate limit",
			code:     hexpoolproto.ErrCodeRateLimited,
			msg:      "assist qps limit reached",
			contains: "请求较频繁",
		},
		{
			name:     "concurrency limit",
			code:     hexpoolproto.ErrCodeRateLimited,
			msg:      "concurrency limit reached",
			contains: "并发已满",
		},
		{
			name:     "no online holder",
			code:     hexpoolproto.ErrCodeNoOnlineHolder,
			msg:      "",
			contains: "没有在线的共享节点",
		},
		{
			name:     "raw lucky 504 html",
			code:     hexpoolproto.ErrCodeInternal,
			msg:      `gateway /hexpool/v1/challenge returned 504: <!DOCTYPE html><html><h1>504 Gateway Timeout</h1></html>`,
			contains: "响应超时",
		},
		{
			name:     "115 encrypted response error",
			code:     "",
			msg:      "rapid upload sha1: rapid upload failed: invalid encrypted response: declared lz4 length 56401 exceeds body length 142",
			contains: "115 网盘秒传接口响应异常",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatUserError(tc.code, tc.msg)
			if !strings.Contains(got, tc.contains) {
				t.Fatalf("FormatUserError(%q, %q) = %q, want substring %q", tc.code, tc.msg, got, tc.contains)
			}
		})
	}
}

func TestFormatAssistLogError(t *testing.T) {
	if got := FormatAssistLogError("", ""); got != "" {
		t.Fatalf("expected empty string for success log, got %q", got)
	}
	got := FormatAssistLogError(hexpoolproto.ErrCodeRateLimited, "hourly assist quota reached")
	if !strings.Contains(got, "本机本小时协助额度已用完") {
		t.Fatalf("unexpected local assist log message: %q", got)
	}
}
