package driver115

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
	"github.com/Qoo-330ml/Hexgate/internal/httpx"
)

// stubExportDirTreeSDK 临时替换 SDK 目录树下载入口，返回给定 reader/错误。
func stubExportDirTreeSDK(t *testing.T, reader io.ReadSeeker, err error) {
	t.Helper()
	previous := openExportDirTreeSDK
	openExportDirTreeSDK = func(*Driver115, context.Context, string) (io.ReadSeeker, error) {
		return reader, err
	}
	t.Cleanup(func() { openExportDirTreeSDK = previous })
}

// stubExportDirTreeDownloadInfo 让 SDK 下载阶段指向 httptest 服务，
// 从而在绕开 115 加密取链 API 的前提下覆盖 openExportDirTreeSDK → DownloadInfo.GetWithContext 的 ctx 传递。
func stubExportDirTreeDownloadInfo(t *testing.T, url string) {
	t.Helper()
	previous := fetchExportDirTreeDownloadInfo
	fetchExportDirTreeDownloadInfo = func(*Driver115, context.Context, string) (*sdkdriver.DownloadInfo, error) {
		return &sdkdriver.DownloadInfo{Url: sdkdriver.FileDownloadUrl{Url: url}}, nil
	}
	t.Cleanup(func() { fetchExportDirTreeDownloadInfo = previous })
}

// countingTransport 替换 http.DefaultTransport，记录请求次数并统一返回错误。
func countingTransport(t *testing.T, requests *int) {
	t.Helper()
	previous := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		*requests++
		return nil, fmt.Errorf("unexpected HTTP request: %s", req.URL)
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
}

func TestReadExportDirTreeDataTooLargeReturnsClearErrorWithoutFallback(t *testing.T) {
	var requests int
	countingTransport(t, &requests)
	stubExportDirTreeSDK(t, bytes.NewReader(bytes.Repeat([]byte("a"), 64)), nil)

	driver := &Driver115{}
	_, err := driver.readExportDirTreeData(context.Background(), "pick-code", 16)
	if err == nil {
		t.Fatalf("readExportDirTreeData() error = nil, want too-large error")
	}
	if !strings.Contains(err.Error(), "目录树文件过大") {
		t.Fatalf("error = %v, want 目录树文件过大", err)
	}
	if !errors.Is(err, httpx.ErrBodyTooLarge) {
		t.Fatalf("error = %v, want wrapped httpx.ErrBodyTooLarge", err)
	}
	if requests != 0 {
		t.Fatalf("HTTP fallback requests = %d, want 0 (不能重复下载一遍)", requests)
	}
}

func TestReadExportDirTreeDataSDKSuccess(t *testing.T) {
	var requests int
	countingTransport(t, &requests)
	stubExportDirTreeSDK(t, bytes.NewReader([]byte("a/b\nc/d\n")), nil)

	driver := &Driver115{}
	data, err := driver.readExportDirTreeData(context.Background(), "pick-code", 1024)
	if err != nil {
		t.Fatalf("readExportDirTreeData() error = %v", err)
	}
	if string(data) != "a/b\nc/d\n" {
		t.Fatalf("data = %q, want %q", data, "a/b\nc/d\n")
	}
	if requests != 0 {
		t.Fatalf("HTTP fallback requests = %d, want 0", requests)
	}
}

func TestReadExportDirTreeDataSDKErrorFallsBackToHTTP(t *testing.T) {
	var requests int
	countingTransport(t, &requests)
	stubExportDirTreeSDK(t, nil, errors.New("sdk download failed"))

	driver := &Driver115{}
	_, err := driver.readExportDirTreeData(context.Background(), "pick-code", 1024)
	if err == nil {
		t.Fatalf("readExportDirTreeData() error = nil, want fallback failure")
	}
	if !strings.Contains(err.Error(), "获取目录树下载链接失败") {
		t.Fatalf("error = %v, want 获取目录树下载链接失败", err)
	}
	if requests == 0 {
		t.Fatalf("HTTP fallback requests = 0, want >0 (SDK 普通失败仍应回退 HTTP)")
	}
}

func TestHTTPDownloadFileContentHonorsContext(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte("too-late"))
	}))
	defer func() {
		close(release)
		server.Close()
	}()

	driver := &Driver115{}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := driver.httpDownloadFileContent(ctx, server.URL+"/tree.txt", 1024)
	if err == nil {
		t.Fatalf("httpDownloadFileContent() error = nil, want ctx deadline error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("httpDownloadFileContent() took %v, want prompt ctx cancellation", elapsed)
	}
}

func TestHTTPDownloadFileContentTooLarge(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("a"), 64))
	}))
	defer server.Close()

	driver := &Driver115{}
	_, err := driver.httpDownloadFileContent(context.Background(), server.URL+"/tree.txt", 16)
	if err == nil {
		t.Fatalf("httpDownloadFileContent() error = nil, want too-large error")
	}
	if !errors.Is(err, httpx.ErrBodyTooLarge) {
		t.Fatalf("error = %v, want wrapped httpx.ErrBodyTooLarge", err)
	}
	if !strings.Contains(err.Error(), "download file content read failed") {
		t.Fatalf("error = %v, want read failed wrapper", err)
	}
}

func TestHTTPDownloadFileContentSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("tree-content"))
	}))
	defer server.Close()

	driver := &Driver115{}
	data, err := driver.httpDownloadFileContent(context.Background(), server.URL+"/tree.txt", 1024)
	if err != nil {
		t.Fatalf("httpDownloadFileContent() error = %v", err)
	}
	if string(data) != "tree-content" {
		t.Fatalf("data = %q, want %q", data, "tree-content")
	}
}

// loopbackTransport 只放行本机 httptest 服务，其它请求计数并直接失败，
// 用于断言「SDK 路径成功时不回退 HTTP」且不会真的打到 115 线上接口。
func loopbackTransport(t *testing.T, requests *int) {
	t.Helper()
	previous := http.DefaultTransport
	base := previous
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Hostname() {
		case "127.0.0.1", "::1", "localhost":
			return base.RoundTrip(req)
		}
		*requests++
		return nil, fmt.Errorf("unexpected HTTP request: %s", req.URL)
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
}

// SDK 下载阶段必须走 DownloadInfo.GetWithContext：调用方 ctx 与读取上限都要生效。
func TestReadExportDirTreeDataSDKDownloadUsesCallerContext(t *testing.T) {
	var requests int
	loopbackTransport(t, &requests)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("a/b\nc/d\n"))
	}))
	defer server.Close()
	stubExportDirTreeDownloadInfo(t, server.URL)

	driver := &Driver115{}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	data, err := driver.readExportDirTreeData(ctx, "pick-code", 1024)
	if err != nil {
		t.Fatalf("readExportDirTreeData() error = %v", err)
	}
	if string(data) != "a/b\nc/d\n" {
		t.Fatalf("data = %q, want %q", data, "a/b\nc/d\n")
	}
	if requests != 0 {
		t.Fatalf("HTTP fallback requests = %d, want 0 (SDK 路径应成功)", requests)
	}
}

func TestReadExportDirTreeDataSDKDownloadStopsOnContextCancel(t *testing.T) {
	var requests int
	loopbackTransport(t, &requests)
	release := make(chan struct{})
	clientGone := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 声明比实际发送更多的内容，让客户端停在 body 读取上。
		w.Header().Set("Content-Length", "4096")
		_, _ = w.Write([]byte("partial"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
			select {
			case clientGone <- struct{}{}:
			default:
			}
		}
	}))
	defer func() {
		close(release)
		server.Close()
	}()
	stubExportDirTreeDownloadInfo(t, server.URL)

	driver := &Driver115{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := driver.readExportDirTreeData(ctx, "pick-code", 1<<20)
		errCh <- err
	}()

	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("readExportDirTreeData() error = nil, want ctx cancellation error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 取消后 SDK 下载未及时返回（body 传输未受调用方 ctx 约束）")
	}

	select {
	case <-clientGone:
	case <-time.After(2 * time.Second):
		t.Fatal("服务端未观察到请求被取消：SDK 下载没有绑定调用方 ctx（可能仍在用不带 ctx 的 Get()）")
	}
}

func TestReadExportDirTreeDataSkipsHTTPFallbackOnNonRetryableErrors(t *testing.T) {
	cases := map[string]error{
		"canceled":   context.Canceled,
		"deadline":   context.DeadlineExceeded,
		"rate limit": errors.New("请求过于频繁"),
		"risk":       errors.New("访问被阻断"),
		"bad cookie": sdkdriver.ErrBadCookie,
	}
	for name, sdkErr := range cases {
		t.Run(name, func(t *testing.T) {
			var requests int
			countingTransport(t, &requests)
			stubExportDirTreeSDK(t, nil, sdkErr)
			driver := &Driver115{}
			_, err := driver.readExportDirTreeData(context.Background(), "pick-code", 1024)
			if err == nil || !errors.Is(err, sdkErr) && !strings.Contains(err.Error(), sdkErr.Error()) {
				t.Fatalf("error = %v, want wrapped %v", err, sdkErr)
			}
			if requests != 0 {
				t.Fatalf("HTTP fallback requests = %d, want 0", requests)
			}
		})
	}
}
