package p115

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	sdkdriver "github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/sdk"
	"github.com/go-resty/resty/v2"
)

func TestDetect115JSONKickout(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantCode int
		wantHit  bool
	}{
		{"numeric 990001", `{"state":false,"errno":990001,"error":"请重新登录"}`, 990001, true},
		{"errcode 990001", `{"state":false,"errno":0,"errcode":990001,"error_msg":"请重新登录"}`, 990001, true},
		{"string errcode 990001", `{"state":false,"errcode":"990001","error_msg":"请重新登录"}`, 990001, true},
		{"string 99", `{"state":false,"errNo":"99","message":"登录已过期"}`, 99, true},
		{"code 40101035", `{"state":false,"code":40101035,"msg":"账号已在其他设备登录"}`, 40101035, true},
		{"state true ignored", `{"state":true,"errno":990001}`, 0, false},
		{"unrelated error ignored", `{"state":false,"errno":20004,"error":"目录已存在"}`, 0, false},
		{"normal response ignored", `{"state":true,"data":{"count":12}}`, 0, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, hit := detect115JSONKickout([]byte(tc.body))
			if hit != tc.wantHit || code != tc.wantCode {
				t.Fatalf("got (%d, %v), want (%d, %v)", code, hit, tc.wantCode, tc.wantHit)
			}
		})
	}
}

func TestApiEventLoggerTriggersFailureOnHTTP200Kickout(t *testing.T) {
	var gotAccount, gotReason string
	SetCookieFailureHandler(func(accountName, reason string) {
		gotAccount = accountName
		gotReason = reason
	})
	t.Cleanup(func() { SetCookieFailureHandler(nil) })

	client := resty.New()
	client.GetClient().Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonHTTPResponse(`{"state":false,"errno":990001,"error":"请重新登录"}`), nil
	})
	logger := newApiEventLogger("cookie", "slot-web", "uid:1001")
	client.OnAfterResponse(logger.restyAfterResponse)

	if _, err := client.R().Get("https://webapi.115.com/files/index_info"); err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	if gotAccount != "slot-web" {
		t.Fatalf("expected account slot-web, got %q", gotAccount)
	}
	if !strings.Contains(gotReason, "990001") {
		t.Fatalf("expected errno 990001 in reason, got %q", gotReason)
	}
	if IsRiskBlockDisableReason(gotReason) {
		t.Fatalf("kickout reason should not be classified as risk block: %q", gotReason)
	}
	if !IsRiskBlockDisableReason("HTTP 405 阿里云阻断页") {
		t.Fatal("expected HTTP 405 block to be classified as risk block")
	}
}

func TestApiEventLoggerTriggersCooldownOnHTTP200RateLimit(t *testing.T) {
	quotaKey := "uid:8811001"
	resetBudgetForTest(quotaKey)
	defer resetBudgetForTest(quotaKey)

	client := resty.New()
	client.GetClient().Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonHTTPResponse(`{"state":false,"errno":0,"error":"请求过于频繁，请稍后再试"}`), nil
	})
	logger := newApiEventLogger("cookie", "slot-rl", quotaKey)
	client.OnAfterResponse(logger.restyAfterResponse)

	if _, err := client.R().Get("https://webapi.115.com/files"); err != nil {
		t.Fatalf("unexpected request error: %v", err)
	}
	snap := GetAccountBudgetSnapshot(quotaKey)
	if !snap.BackgroundBlocked || snap.RateLimitStrikes < 1 {
		t.Fatalf("expected HTTP 200 JSON rate-limit to trigger cooldown, got %+v", snap)
	}
}

func TestDirectHTTPEnforcesBudgetCooldownAndRecordsRateLimit(t *testing.T) {
	cookie := "UID=8811002_A1_1710000000; CID=c1; SEID=s1; KID=k1"
	quotaKey := QuotaKeyForCookie(cookie, "direct-http-test")
	resetBudgetForTest(quotaKey)
	defer resetBudgetForTest(quotaKey)

	var hits atomic.Int32
	mockHTTP := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			hits.Add(1)
			return statusHTTPResponse(http.StatusMethodNotAllowed, `<html><title>405</title>errors.aliyun.com</html>`), nil
		}),
	}
	drv := &Driver115{
		cookie:      cookie,
		accountName: "direct-http-test",
		proxy:       "mock",
		proxyHTTP:   mockHTTP,
	}

	// 1. First direct-HTTP call hits HTTP 405 -> must record cooldown and return ErrRiskBlocked.
	_, err := drv.httpExportDir(context.Background(), "12345")
	if !errors.Is(err, sdkdriver.ErrRiskBlocked) {
		t.Fatalf("expected ErrRiskBlocked on 405 export_dir, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 HTTP hit, got %d", hits.Load())
	}
	snap := GetAccountBudgetSnapshot(quotaKey)
	if !snap.BackgroundBlocked || snap.RateLimitStrikes < 1 {
		t.Fatalf("expected direct-HTTP 405 to activate account cooldown, got %+v", snap)
	}

	// 2. Subsequent direct-HTTP calls during cooldown must be blocked BEFORE hitting network.
	if _, err := drv.downloadDirFolders(context.Background(), "pc_dir"); !errors.Is(err, ErrRateLimitCooldown) {
		t.Fatalf("expected downloadDirFolders blocked by cooldown, got %v", err)
	}
	if _, err := drv.skimFiles(context.Background(), []string{"f1"}); !errors.Is(err, ErrRateLimitCooldown) {
		t.Fatalf("expected skimFiles blocked by cooldown, got %v", err)
	}
	if _, err := drv.RecentChatMessageIDs(context.Background(), "10001", 10); !errors.Is(err, ErrRateLimitCooldown) {
		t.Fatalf("expected chatForm blocked by cooldown, got %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 0 extra network calls during cooldown, got total hits=%d", hits.Load())
	}
}
