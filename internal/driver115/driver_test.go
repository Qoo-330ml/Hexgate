package driver115

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
)

func TestDownloadDirsReturnsFileInfoError(t *testing.T) {
	previousTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.Path {
		case "/app/chrome/downfolders", "/app/chrome/downfiles":
			body = `{"state":true,"errno":0,"data":{"list":[{"fid":"file-1","fn":"","pid":"root-id","pc":"pick-code"}],"has_next_page":false}}`
			if req.URL.Path == "/app/chrome/downfolders" {
				body = `{"state":true,"errno":0,"data":{"list":[],"has_next_page":false}}`
			}
		case "/files/file":
			body = `{"state":false,"errno":400,"error":"参数错误"}`
		default:
			return nil, fmt.Errorf("unexpected request path: %s", req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	defer func() { http.DefaultTransport = previousTransport }()

	driver := &Driver115{cookie: "test-cookie"}
	_, err := driver.downloadDirs(context.Background(), "dir-pick-code", "root-id", "video/movie", false)
	if err == nil || !strings.Contains(err.Error(), "files/file failed") {
		t.Fatalf("downloadDirs error = %v, want files/file failure", err)
	}
}

func TestExportStrmDirTreeEntriesDoesNotFallbackToExportDir(t *testing.T) {
	previousTransport := http.DefaultTransport
	var exportDirCalls int
	var requestPaths []string
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requestPaths = append(requestPaths, req.Method+" "+req.URL.String())
		var body string
		switch req.URL.Path {
		case "/files/get_info":
			body = `{"state":true,"data":[{"cid":"root-id","n":"anime","pc":"dir-pick-code"}]}`
		case "/app/chrome/downfolders":
			body = `{"state":true,"errno":0,"data":{"list":[],"has_next_page":false}}`
		case "/app/chrome/downfiles":
			body = `{"state":true,"errno":0,"data":{"list":[{"fid":"file-1","fn":"","pid":"root-id","pc":"pick-code"}],"has_next_page":false}}`
		case "/files/file":
			body = `{"state":false,"errno":400,"error":"参数错误"}`
		case "/files/export_dir":
			exportDirCalls++
			return nil, fmt.Errorf("export_dir should not be called")
		default:
			return nil, fmt.Errorf("unexpected request path: %s", req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	defer func() { http.DefaultTransport = previousTransport }()

	driver := &Driver115{
		client: sdkdriver.New().SetHttpClient(&http.Client{Transport: http.DefaultTransport}).ImportCredential(&sdkdriver.Credential{
			UID:  "uid",
			CID:  "cid",
			SEID: "seid",
			KID:  "kid",
		}),
		cookie: "test-cookie",
	}
	_, err := driver.ExportStrmDirTreeEntries(context.Background(), "root-id", "video/anime", time.Minute)
	if err == nil || !strings.Contains(err.Error(), "files/file failed") {
		t.Fatalf("ExportStrmDirTreeEntries error = %v, want files/file failure; requests=%v", err, requestPaths)
	}
	if exportDirCalls != 0 {
		t.Fatalf("export_dir was called %d times after STRM listing failure", exportDirCalls)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// sdkHTTPClient 复用连接池并保留代理设置：取链/上传都走同一个 client，
// 避免每次请求重建 TLS 连接（冷启动直接多一个往返）。
func TestSDKHTTPClientPoolAndProxy(t *testing.T) {
	plain := sdkHTTPClient("")
	transport, ok := plain.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", plain.Transport)
	}
	if transport.MaxIdleConnsPerHost != 16 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want 16", transport.MaxIdleConnsPerHost)
	}
	// 未显式指定代理时保留 DefaultTransport 的 ProxyFromEnvironment（尊重 HTTP_PROXY 环境变量）。
	if transport.Proxy == nil {
		t.Fatal("proxy func should inherit DefaultTransport's ProxyFromEnvironment")
	}
	if plain.Timeout != 0 {
		t.Fatalf("Timeout = %v, want 0 (由 ctx 控制时长)", plain.Timeout)
	}

	proxied := sdkHTTPClient("http://127.0.0.1:7890")
	proxiedTransport, ok := proxied.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("proxied transport type = %T, want *http.Transport", proxied.Transport)
	}
	if proxiedTransport.Proxy == nil {
		t.Fatal("proxy func should be set")
	}
	req, err := http.NewRequest(http.MethodGet, "https://proapi.115.com/app/chrome/downurl", nil)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL, err := proxiedTransport.Proxy(req)
	if err != nil || proxyURL == nil {
		t.Fatalf("proxy lookup = %v, %v", proxyURL, err)
	}
	if proxyURL.String() != "http://127.0.0.1:7890" {
		t.Fatalf("proxy = %q, want http://127.0.0.1:7890", proxyURL.String())
	}
}
