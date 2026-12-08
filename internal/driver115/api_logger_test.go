package driver115

import (
	"net/http"
	"strings"
	"testing"
)

func TestShouldDisableCookieResponse(t *testing.T) {
	if !shouldDisableCookieResponse(http.StatusUnauthorized, "") {
		t.Fatal("401 should disable cookie")
	}
	if !shouldDisableCookieResponse(http.StatusMethodNotAllowed, `<html><img src="https://errors.aliyun.com/images/405.png"></html>`) {
		t.Fatal("aliyun 405 block should disable cookie")
	}
	if shouldDisableCookieResponse(http.StatusMethodNotAllowed, "plain method not allowed") {
		t.Fatal("plain 405 should not disable cookie")
	}
}

func TestAPISystemLogMessageSummarizesAliyunBlock(t *testing.T) {
	body := `<!doctypehtml><html><title>405</title><textarea id="renderData">{"traceid":"2f6a1faf17833912276778439e1a76","lang":"cn"}</textarea></html>`
	msg := apiSystemLogMessage("GET", "share_snap", "https://115cdn.com/webapi/share/snap?share_code=abc&receive_code=123", http.StatusMethodNotAllowed, 12, body, "Qoo")
	if strings.Contains(msg, "<!doctypehtml") || strings.Contains(msg, "<html") {
		t.Fatalf("system log contains html: %s", msg)
	}
	for _, want := range []string{"status=405", "api=share_snap", "account=Qoo", "share_code=abc", "traceid=2f6a1faf17833912276778439e1a76"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("system log %q missing %q", msg, want)
		}
	}
}
