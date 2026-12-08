package driver115open

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/httpx"
)

// roundTripFunc 让测试用假 Transport 拦截请求（httpx 的共享 Transport 在请求时
// 解析 http.DefaultTransport，因此替换它即可拦截 115 Open 的全部 API 调用）。
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// repeatReader 无限输出同一字节，用于构造「超限」响应体而不必分配整块内存。
type repeatReader struct{}

func (repeatReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

func withDefaultTransport(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	previous := http.DefaultTransport
	http.DefaultTransport = rt
	t.Cleanup(func() { http.DefaultTransport = previous })
}

func TestNewAPIHTTPClientKeepsThirtySecondTimeout(t *testing.T) {
	client := newAPIHTTPClient()
	if client.Timeout != 30*time.Second {
		t.Fatalf("client.Timeout = %v, want 30s", client.Timeout)
	}
	if client.Transport == nil {
		t.Fatal("client.Transport = nil, want shared httpx transport")
	}
	if client.Transport != httpx.Default().Transport {
		t.Fatal("client.Transport should reuse httpx shared transport")
	}
	if httpClient := NewDriver115Open("id", "", "").httpClient; httpClient.Timeout != 30*time.Second {
		t.Fatalf("NewDriver115Open client.Timeout = %v, want 30s", httpClient.Timeout)
	}
	if httpClient := NewDriver115OpenWithExpiry("id", "", "", 1, 1).httpClient; httpClient.Timeout != 30*time.Second {
		t.Fatalf("NewDriver115OpenWithExpiry client.Timeout = %v, want 30s", httpClient.Timeout)
	}
}

func TestAPIRequestRejectsOversizedResponse(t *testing.T) {
	withDefaultTransport(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(io.LimitReader(repeatReader{}, httpx.MaxResponseBytes+1)),
			Request:    req,
		}, nil
	}))

	d := NewDriver115Open("client-id", "refresh", "access")
	info, err := d.GetAccountInfo(context.Background())
	if err == nil {
		t.Fatalf("GetAccountInfo() error = nil, want body size limit error")
	}
	if !errors.Is(err, httpx.ErrBodyTooLarge) {
		t.Fatalf("GetAccountInfo() error = %v, want ErrBodyTooLarge", err)
	}
	if info != nil {
		t.Fatalf("GetAccountInfo() = %+v, want nil", info)
	}
}

func TestAPIRequestHonorsContextDeadline(t *testing.T) {
	withDefaultTransport(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		<-req.Context().Done()
		return nil, req.Context().Err()
	}))

	d := NewDriver115Open("client-id", "refresh", "access")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	if _, err := d.GetAccountInfo(ctx); err == nil {
		t.Fatal("GetAccountInfo() error = nil, want deadline error")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("GetAccountInfo() error = %v, want context deadline exceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("GetAccountInfo() blocked %v, want prompt return", elapsed)
	}
}
