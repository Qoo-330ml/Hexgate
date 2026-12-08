package driver115

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
)

// fakeFetcher 是可注入的假取链函数，用于在不访问网络的前提下测试降级策略。
type fakeFetcher struct {
	calls atomic.Int32

	mu  sync.Mutex
	fn  func(ctx context.Context, pickCode, ua string) (*sdkdriver.DownloadInfo, error)
	err error
	url string
}

func (f *fakeFetcher) fetcher() downloadFetcher {
	return func(ctx context.Context, pickCode, ua string) (*sdkdriver.DownloadInfo, error) {
		f.calls.Add(1)
		f.mu.Lock()
		fn, err, url := f.fn, f.err, f.url
		f.mu.Unlock()
		if fn != nil {
			return fn(ctx, pickCode, ua)
		}
		if err != nil {
			return nil, err
		}
		return &sdkdriver.DownloadInfo{
			Url:      sdkdriver.FileDownloadUrl{Url: url},
			FileName: "file.mkv",
			PickCode: pickCode,
		}, nil
	}
}

func (f *fakeFetcher) count() int { return int(f.calls.Load()) }

func okURL(url string) *fakeFetcher { return &fakeFetcher{url: url} }

func failWith(err error) *fakeFetcher { return &fakeFetcher{err: err} }

func newFallbackTestDriver() *Driver115 { return &Driver115{} }

func TestFetchDownloadInfoAndroidSuccessNoChromeCall(t *testing.T) {
	d := newFallbackTestDriver()
	android := okURL("https://cdn.example/android")
	chrome := okURL("https://cdn.example/chrome")

	info, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.Url.Url != "https://cdn.example/android" {
		t.Fatalf("unexpected url: %s", info.Url.Url)
	}
	if android.count() != 1 || chrome.count() != 0 {
		t.Fatalf("期望只调用 Android 一次: android=%d chrome=%d", android.count(), chrome.count())
	}
}

func TestFetchDownloadInfoFallsBackOnDegradableError(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "响应无法解析", err: errors.New("invalid character '<' looking for beginning of value")},
		{name: "接口不可用", err: fmt.Errorf("unexpected error: %w", sdkdriver.ErrUnexpected)},
		{name: "空链接哨兵", err: errAndroidEmptyDownloadURL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newFallbackTestDriver()
			android := failWith(tc.err)
			chrome := okURL("https://cdn.example/chrome")

			info, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if info.Url.Url != "https://cdn.example/chrome" {
				t.Fatalf("unexpected url: %s", info.Url.Url)
			}
			if android.count() != 1 || chrome.count() != 1 {
				t.Fatalf("期望各调用一次: android=%d chrome=%d", android.count(), chrome.count())
			}
		})
	}
}

func TestFetchDownloadInfoEmptyAndroidURLFallsBack(t *testing.T) {
	d := newFallbackTestDriver()
	android := okURL("")
	chrome := okURL("https://cdn.example/chrome")

	info, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.Url.Url != "https://cdn.example/chrome" {
		t.Fatalf("unexpected url: %s", info.Url.Url)
	}
}

func TestFetchDownloadInfoDoesNotFallBackOnNonDegradableErrors(t *testing.T) {
	timeoutErr := &net.DNSError{Err: "i/o timeout", IsTimeout: true}
	cases := []struct {
		name         string
		err          error
		ctxCanceled  bool
		wantFailures int
	}{
		{name: "context.Canceled", err: context.Canceled},
		// 调用方 ctx 到期/网络超时属于“接口当前不可用”：本次不降级，但计入熔断失败。
		{name: "context.DeadlineExceeded", err: context.DeadlineExceeded, wantFailures: 1},
		{name: "网络超时", err: timeoutErr, wantFailures: 1},
		{name: "sdk 限流", err: fmt.Errorf("wrap: %w", sdkdriver.ErrRateLimited)},
		{name: "sdk 风控", err: fmt.Errorf("wrap: %w", sdkdriver.ErrRiskBlocked)},
		{name: "115 风控文案", err: errors.New("下载失败: 访问的URL可能对网站造成安全威胁")},
		{name: "115 阻断文案", err: errors.New("访问被阻断")},
		{name: "115 限流文案", err: errors.New("请求过于频繁，请稍后再试")},
		{name: "rate limit 文案", err: errors.New("rate limit exceeded")},
		{name: "ctx 已取消", err: errors.New("boom"), ctxCanceled: true},
		// 账号/凭据失效类：Chrome 接口同样致命，不降级也不计入熔断。
		// 注：ErrExpiredCookie 不在此列，SDK 对它的分类过宽，已改为“可降级但不计数”。
		{name: "凭据失效", err: sdkdriver.ErrCredentialInvalid},
		{name: "未登录", err: sdkdriver.ErrNotLogin},
		{name: "bad cookie", err: sdkdriver.ErrBadCookie},
		{name: "会话被踢出", err: sdkdriver.ErrSessionExited},
		{name: "pick_code 不存在", err: sdkdriver.ErrPickCodeNotExist},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newFallbackTestDriver()
			android := failWith(tc.err)
			chrome := okURL("https://cdn.example/chrome")

			ctx := context.Background()
			if tc.ctxCanceled {
				canceled, cancel := context.WithCancel(context.Background())
				cancel()
				ctx = canceled
			}

			info, err := d.fetchDownloadInfo(ctx, "pick", "ua", android.fetcher(), chrome.fetcher())
			if err == nil || info != nil {
				t.Fatalf("期望直接返回错误, got info=%v err=%v", info, err)
			}
			if chrome.count() != 0 {
				t.Fatalf("限流/风控/取消/超时不应降级到 Chrome, chrome 调用 %d 次", chrome.count())
			}
			if !errors.Is(err, tc.err) && !strings.Contains(err.Error(), tc.err.Error()) {
				t.Fatalf("错误应保留原始原因: %v", err)
			}
			if d.androidHealth.circuitOpen(time.Now()) {
				t.Fatal("非可降级错误不应触发熔断")
			}
			if got := androidFailureCount(d); got != tc.wantFailures {
				t.Fatalf("熔断失败计数 = %d, want %d", got, tc.wantFailures)
			}
		})
	}
}

func TestFetchDownloadInfoCircuitBreakerOpensAfterRepeatedFailures(t *testing.T) {
	d := newFallbackTestDriver()
	android := failWith(errors.New("invalid character"))
	chrome := okURL("https://cdn.example/chrome")

	for i := 0; i < androidFallbackFailureThreshold; i++ {
		if _, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher()); err != nil {
			t.Fatalf("第 %d 次取链失败: %v", i+1, err)
		}
	}
	if android.count() != androidFallbackFailureThreshold {
		t.Fatalf("熔断前应调用 Android %d 次, got %d", androidFallbackFailureThreshold, android.count())
	}
	if !d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("连续可降级失败达到阈值后熔断应打开")
	}

	// 熔断期间直接走 Chrome，不再调用 Android。
	for i := 0; i < 5; i++ {
		if _, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher()); err != nil {
			t.Fatalf("熔断期间取链失败: %v", err)
		}
	}
	if android.count() != androidFallbackFailureThreshold {
		t.Fatalf("熔断期间不应再调用 Android, got %d", android.count())
	}
	if chrome.count() != androidFallbackFailureThreshold+5 {
		t.Fatalf("熔断期间应全部走 Chrome, got %d", chrome.count())
	}
}

func TestFetchDownloadInfoCircuitBreakerProbeAfterCooldown(t *testing.T) {
	d := newFallbackTestDriver()
	android := failWith(errors.New("invalid character"))
	chrome := okURL("https://cdn.example/chrome")

	for i := 0; i < androidFallbackFailureThreshold; i++ {
		if _, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher()); err != nil {
			t.Fatalf("第 %d 次取链失败: %v", i+1, err)
		}
	}
	beforeProbe := android.count()

	// 模拟 60s 冷却到期。
	d.androidHealth.mu.Lock()
	d.androidHealth.openUntil = time.Now().Add(-time.Second)
	d.androidHealth.mu.Unlock()

	// 到期后试探一次：仍然失败则重新熔断，且后续请求不再打 Android。
	if _, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher()); err != nil {
		t.Fatalf("试探请求失败: %v", err)
	}
	if android.count() != beforeProbe+1 {
		t.Fatalf("冷却到期后应试探一次 Android, got %d", android.count())
	}
	if !d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("试探失败后熔断应重新打开")
	}
	if _, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher()); err != nil {
		t.Fatalf("试探失败后的请求失败: %v", err)
	}
	if android.count() != beforeProbe+1 {
		t.Fatalf("试探失败后应重新熔断, got android=%d", android.count())
	}
}

func TestFetchDownloadInfoCircuitBreakerProbeSuccessResets(t *testing.T) {
	d := newFallbackTestDriver()
	failingAndroid := failWith(errors.New("invalid character"))
	chrome := okURL("https://cdn.example/chrome")

	for i := 0; i < androidFallbackFailureThreshold; i++ {
		if _, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", failingAndroid.fetcher(), chrome.fetcher()); err != nil {
			t.Fatalf("第 %d 次取链失败: %v", i+1, err)
		}
	}
	if !d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("熔断应已打开")
	}

	d.androidHealth.mu.Lock()
	d.androidHealth.openUntil = time.Now().Add(-time.Second)
	d.androidHealth.mu.Unlock()

	recoveredAndroid := okURL("https://cdn.example/android")
	info, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", recoveredAndroid.fetcher(), chrome.fetcher())
	if err != nil {
		t.Fatalf("试探成功时不应报错: %v", err)
	}
	if info.Url.Url != "https://cdn.example/android" {
		t.Fatalf("试探成功应使用 Android 结果: %s", info.Url.Url)
	}
	if d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("试探成功后熔断应重置")
	}
	// 重置后下一次仍优先走 Android。
	if _, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", recoveredAndroid.fetcher(), chrome.fetcher()); err != nil {
		t.Fatalf("重置后取链失败: %v", err)
	}
	if recoveredAndroid.count() != 2 {
		t.Fatalf("重置后应继续优先调用 Android, got %d", recoveredAndroid.count())
	}
}

func TestFetchDownloadInfoBothAPIsFail(t *testing.T) {
	d := newFallbackTestDriver()
	android := failWith(errors.New("invalid character"))
	chrome := failWith(errors.New("proxy error"))

	_, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher())
	if err == nil {
		t.Fatal("两个接口都失败时应返回错误")
	}
	if !strings.Contains(err.Error(), "both Android and Chrome API") {
		t.Fatalf("错误信息应保留失败语义: %v", err)
	}
}

func TestFetchDownloadInfoChromeEmptyURLIsError(t *testing.T) {
	d := newFallbackTestDriver()
	android := failWith(errors.New("invalid character"))
	chrome := okURL("")

	_, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher())
	if err == nil || !strings.Contains(err.Error(), "empty download url") {
		t.Fatalf("Chrome 返回空链接应报错, got %v", err)
	}
}

func TestFetchDownloadInfoCircuitBreakerConcurrentSafety(t *testing.T) {
	d := newFallbackTestDriver()
	android := failWith(errors.New("invalid character"))
	chrome := okURL("https://cdn.example/chrome")

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher()); err != nil {
					t.Errorf("并发取链失败: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	if !d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("并发失败后熔断应打开")
	}
}

func TestClassifyAndroidFailure(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want androidFailurePolicy
	}{
		{name: "nil", err: nil, want: policyStop},
		{name: "解析失败", err: errors.New("unmarshal failed"), want: policyFallback},
		{name: "空链接", err: errAndroidEmptyDownloadURL, want: policyFallback},
		{name: "取消", err: context.Canceled, want: policyStop},
		// 调用方 ctx 到期多半意味着 Android 端点挂住：本次不降级，但必须计数。
		{name: "调用方到期", err: context.DeadlineExceeded, want: policyStopCountFailure},
		{name: "网络超时", err: &net.DNSError{Err: "i/o timeout", IsTimeout: true}, want: policyStopCountFailure},
		{name: "os 到期", err: os.ErrDeadlineExceeded, want: policyStopCountFailure},
		{name: "风险阻断", err: sdkdriver.ErrRiskBlocked, want: policyStop},
		{name: "限流", err: sdkdriver.ErrRateLimited, want: policyStop},
		// ErrExpiredCookie 分类过宽：允许降级到 Chrome，但不计入熔断失败。
		{name: "cookie 过期", err: sdkdriver.ErrExpiredCookie, want: policyFallbackNoCount},
		{name: "cookie 过期文案", err: errors.New("115 登录已失效, 请重新登录"), want: policyFallbackNoCount},
		{name: "凭据失效", err: fmt.Errorf("wrap: %w", sdkdriver.ErrCredentialInvalid), want: policyStop},
		{name: "未登录", err: sdkdriver.ErrNotLogin, want: policyStop},
		{name: "会话失效", err: sdkdriver.ErrSessionExited, want: policyStop},
		{name: "密码错误", err: sdkdriver.ErrPasswordIncorrect, want: policyStop},
		{name: "pick_code 不存在", err: sdkdriver.ErrPickCodeNotExist, want: policyStop},
		{name: "目录不可下载", err: sdkdriver.ErrDownloadDirectory, want: policyStop},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyAndroidFailure(context.Background(), tc.err); got != tc.want {
				t.Fatalf("classifyAndroidFailure(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func androidFailureCount(d *Driver115) int {
	d.androidHealth.mu.Lock()
	defer d.androidHealth.mu.Unlock()
	return d.androidHealth.failures
}

func TestFetchDownloadInfoAccountErrorsDoNotOpenCircuit(t *testing.T) {
	d := newFallbackTestDriver()
	// 凭据失效对 Chrome 接口同样致命（ErrExpiredCookie 另见可降级不计数用例）。
	android := failWith(fmt.Errorf("wrap: %w", sdkdriver.ErrCredentialInvalid))
	chrome := okURL("https://cdn.example/chrome")

	for i := 0; i < androidFallbackFailureThreshold+2; i++ {
		if _, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher()); err == nil {
			t.Fatal("账号失效应直接返回错误")
		}
	}
	if chrome.count() != 0 {
		t.Fatalf("账号失效不应降级到 Chrome, chrome 调用 %d 次", chrome.count())
	}
	if got := androidFailureCount(d); got != 0 {
		t.Fatalf("账号失效不应计入熔断失败, got %d", got)
	}
	if d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("账号失效不应打开熔断")
	}
}

func TestFetchDownloadInfoRepeatedNetworkTimeoutsOpenCircuit(t *testing.T) {
	d := newFallbackTestDriver()
	timeout := &net.DNSError{Err: "i/o timeout", IsTimeout: true}
	android := failWith(timeout)
	chrome := okURL("https://cdn.example/chrome")

	// 持续超时时本次仍不降级（避免请求翻倍），但会计入熔断失败。
	for i := 0; i < androidFallbackFailureThreshold; i++ {
		if _, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher()); err == nil {
			t.Fatalf("第 %d 次超时应直接返回错误", i+1)
		}
		if chrome.count() != 0 {
			t.Fatalf("第 %d 次超时不应降级到 Chrome", i+1)
		}
	}
	if !d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("连续网络超时达到阈值后熔断应打开")
	}

	// 熔断打开后：后续请求跳过 Android 直接走 Chrome。
	beforeAndroid := android.count()
	info, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher())
	if err != nil {
		t.Fatalf("熔断后取链失败: %v", err)
	}
	if info.Url.Url != "https://cdn.example/chrome" {
		t.Fatalf("熔断后应使用 Chrome 结果: %s", info.Url.Url)
	}
	if android.count() != beforeAndroid {
		t.Fatalf("熔断期间不应再调用 Android, got %d", android.count())
	}
	if chrome.count() != 1 {
		t.Fatalf("熔断期间应调用 Chrome 一次, got %d", chrome.count())
	}
}

func TestFetchDownloadInfoCallerDeadlineCountsTowardCircuitBreaker(t *testing.T) {
	d := newFallbackTestDriver()
	chrome := okURL("https://cdn.example/chrome")
	android := &fakeFetcher{}
	android.fn = func(ctx context.Context, pickCode, ua string) (*sdkdriver.DownloadInfo, error) {
		// 模拟 Android 端点挂住，直到调用方 ctx 到期。
		<-ctx.Done()
		return nil, ctx.Err()
	}

	for i := 0; i < androidFallbackFailureThreshold; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, err := d.fetchDownloadInfo(ctx, "pick", "ua", android.fetcher(), chrome.fetcher())
		cancel()
		if err == nil {
			t.Fatalf("第 %d 次 ctx 到期应直接返回错误", i+1)
		}
		if chrome.count() != 0 {
			t.Fatalf("第 %d 次 ctx 到期不应降级到 Chrome", i+1)
		}
	}
	if !d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("调用方 ctx 持续到期应计入熔断失败并打开熔断")
	}

	// 熔断打开后：后续请求跳过 Android，直接走 Chrome。
	beforeAndroid := android.count()
	info, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher())
	if err != nil {
		t.Fatalf("熔断后取链失败: %v", err)
	}
	if info.Url.Url != "https://cdn.example/chrome" {
		t.Fatalf("熔断后应使用 Chrome 结果: %s", info.Url.Url)
	}
	if android.count() != beforeAndroid {
		t.Fatalf("熔断期间不应再调用 Android, got %d", android.count())
	}
}

func TestFetchDownloadInfoCanceledDoesNotCountFailure(t *testing.T) {
	d := newFallbackTestDriver()
	android := failWith(context.Canceled)
	chrome := okURL("https://cdn.example/chrome")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := d.fetchDownloadInfo(canceled, "pick", "ua", android.fetcher(), chrome.fetcher()); err == nil {
		t.Fatal("客户端主动取消应直接返回错误")
	}
	if chrome.count() != 0 {
		t.Fatalf("取消不应降级到 Chrome, chrome 调用 %d 次", chrome.count())
	}
	if got := androidFailureCount(d); got != 0 {
		t.Fatalf("客户端主动取消不应计入熔断失败, got %d", got)
	}
}

func TestFetchDownloadInfoExpiredCookieFallsBackWithoutCounting(t *testing.T) {
	d := newFallbackTestDriver()
	android := failWith(fmt.Errorf("wrap: %w", sdkdriver.ErrExpiredCookie))
	chrome := okURL("https://cdn.example/chrome")

	for i := 0; i < androidFallbackFailureThreshold+2; i++ {
		info, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", android.fetcher(), chrome.fetcher())
		if err != nil {
			t.Fatalf("第 %d 次取链应降级成功: %v", i+1, err)
		}
		if info.Url.Url != "https://cdn.example/chrome" {
			t.Fatalf("第 %d 次应使用 Chrome 结果: %s", i+1, info.Url.Url)
		}
	}
	if got := androidFailureCount(d); got != 0 {
		t.Fatalf("ErrExpiredCookie 不应计入熔断失败, got %d", got)
	}
	if d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("ErrExpiredCookie 不应打开熔断")
	}
	if chrome.count() != androidFallbackFailureThreshold+2 {
		t.Fatalf("每次都应降级到 Chrome, got %d", chrome.count())
	}
}

func TestFetchDownloadInfoProbeAbortRollsBackCircuit(t *testing.T) {
	d := newFallbackTestDriver()
	chrome := okURL("https://cdn.example/chrome")

	// 先打开熔断。
	for i := 0; i < androidFallbackFailureThreshold; i++ {
		d.androidHealth.recordFailure(time.Now())
	}
	if !d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("前置条件：熔断应已打开")
	}

	// 模拟冷却到期：下一次调用是半开探测。
	d.androidHealth.mu.Lock()
	d.androidHealth.openUntil = time.Now().Add(-time.Second)
	d.androidHealth.mu.Unlock()
	beforeFailures := androidFailureCount(d)

	// 探测被“无结论”的错误（限流）打断：不应延长熔断窗口。
	rateLimited := failWith(fmt.Errorf("wrap: %w", sdkdriver.ErrRateLimited))
	if _, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", rateLimited.fetcher(), chrome.fetcher()); err == nil {
		t.Fatal("限流时应直接返回错误")
	}
	if d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("探测被限流打断后不应重新关闭 60s（应回滚到探测前的已到期状态）")
	}
	if got := androidFailureCount(d); got != beforeFailures {
		t.Fatalf("回滚后失败计数应恢复为 %d, got %d", beforeFailures, got)
	}
	// 回滚后下一次请求仍应尝试 Android（而不是被平白关 60s）。
	recovered := okURL("https://cdn.example/android")
	info, err := d.fetchDownloadInfo(context.Background(), "pick", "ua", recovered.fetcher(), chrome.fetcher())
	if err != nil {
		t.Fatalf("回滚后取链失败: %v", err)
	}
	if info.Url.Url != "https://cdn.example/android" {
		t.Fatalf("回滚后应再次尝试 Android: %s", info.Url.Url)
	}
	if recovered.count() != 1 {
		t.Fatalf("回滚后应调用 Android 一次, got %d", recovered.count())
	}
}

func TestInitClientsResetsAndroidCircuit(t *testing.T) {
	previousTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"state":true,"data":{"android":{"version_code":"30.5.1"}}}`)),
			Request:    req,
		}, nil
	})
	defer func() { http.DefaultTransport = previousTransport }()

	d := &Driver115{}
	for i := 0; i < androidFallbackFailureThreshold; i++ {
		d.androidHealth.recordFailure(time.Now())
	}
	if !d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("前置条件：熔断应已打开")
	}

	d.InitClients("UID=1_abc;CID=cid;SEID=seid;KID=kid")

	if d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("成功更换凭据后应重置 Android 取链熔断")
	}
	if got := androidFailureCount(d); got != 0 {
		t.Fatalf("成功更换凭据后熔断失败计数应清零, got %d", got)
	}
}

func TestInitClientsBadCookieKeepsCircuit(t *testing.T) {
	d := &Driver115{}
	for i := 0; i < androidFallbackFailureThreshold; i++ {
		d.androidHealth.recordFailure(time.Now())
	}
	if !d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("前置条件：熔断应已打开")
	}

	d.InitClients("bad-cookie")

	if !d.androidHealth.circuitOpen(time.Now()) {
		t.Fatal("凭据解析失败时不应重置熔断")
	}
}
