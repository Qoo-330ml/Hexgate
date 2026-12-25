package httpx

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestReadAllLimitedNormal(t *testing.T) {
	payload := []byte("hello-httpx")
	got, err := ReadAllLimited(bytes.NewReader(payload), 1024)
	if err != nil {
		t.Fatalf("ReadAllLimited() error = %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("ReadAllLimited() = %q, want %q", got, payload)
	}
}

func TestReadAllLimitedExactLimit(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), 64)
	got, err := ReadAllLimited(bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatalf("ReadAllLimited() error = %v", err)
	}
	if len(got) != len(payload) {
		t.Fatalf("len(ReadAllLimited()) = %d, want %d", len(got), len(payload))
	}
}

func TestReadAllLimitedOverLimit(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), 65)
	got, err := ReadAllLimited(bytes.NewReader(payload), 64)
	if err == nil {
		t.Fatalf("ReadAllLimited() error = nil, want size limit error")
	}
	if !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("ReadAllLimited() error = %v, want ErrBodyTooLarge", err)
	}
	if got != nil {
		t.Fatalf("ReadAllLimited() data = %d bytes, want nil", len(got))
	}
}

func TestReadAllLimitedDefaultLimit(t *testing.T) {
	if MaxResponseBytes != 32<<20 {
		t.Fatalf("MaxResponseBytes = %d, want %d", MaxResponseBytes, int64(32<<20))
	}
	got, err := ReadAllLimited(strings.NewReader("ok"), 0)
	if err != nil {
		t.Fatalf("ReadAllLimited() error = %v", err)
	}
	if string(got) != "ok" {
		t.Fatalf("ReadAllLimited() = %q, want %q", got, "ok")
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestReadAllLimitedReadError(t *testing.T) {
	if _, err := ReadAllLimited(failingReader{}, 16); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("ReadAllLimited() error = %v, want read error", err)
	}
}

func TestClientsConfiguredAsExpected(t *testing.T) {
	def := Default()
	if def == nil || def == http.DefaultClient {
		t.Fatalf("Default() = %v, want dedicated shared client", def)
	}
	if def.Timeout != DefaultTimeout {
		t.Fatalf("Default().Timeout = %v, want %v", def.Timeout, DefaultTimeout)
	}
	stream := Streaming()
	if stream == nil || stream == http.DefaultClient {
		t.Fatalf("Streaming() = %v, want dedicated shared client", stream)
	}
	if stream.Timeout != 0 {
		t.Fatalf("Streaming().Timeout = %v, want 0 (no overall timeout)", stream.Timeout)
	}
	if stream.Transport != def.Transport {
		t.Fatalf("Streaming() transport = %v, want shared transport with Default()", stream.Transport)
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport type = %T, want *http.Transport", http.DefaultTransport)
	}
	transport := tuneTransport(base)
	if transport == base {
		t.Fatalf("tuneTransport() = %v, want cloned transport", transport)
	}
	if transport.MaxIdleConnsPerHost != 32 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want 32", transport.MaxIdleConnsPerHost)
	}
	custom := NewClient(15 * time.Second)
	if custom.Timeout != 15*time.Second {
		t.Fatalf("NewClient(15s).Timeout = %v, want 15s", custom.Timeout)
	}
	if custom.Transport != def.Transport {
		t.Fatalf("NewClient() transport = %v, want shared transport", custom.Transport)
	}
	if transport.IdleConnTimeout != 90*time.Second {
		t.Fatalf("IdleConnTimeout = %v, want 90s", transport.IdleConnTimeout)
	}
	if transport.TLSHandshakeTimeout != 10*time.Second {
		t.Fatalf("TLSHandshakeTimeout = %v, want 10s", transport.TLSHandshakeTimeout)
	}
	if transport.ResponseHeaderTimeout != 30*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 30s", transport.ResponseHeaderTimeout)
	}
}

func TestDefaultClientUsesSwappedDefaultTransport(t *testing.T) {
	previous := http.DefaultTransport
	var hits int
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("swapped")),
			Request:    req,
		}, nil
	})
	defer func() {
		http.DefaultTransport = previous
		// 还原后立即重建共享 Transport，避免后续用例命中假 Transport。
		sharedTransport.current()
	}()

	resp, err := Default().Get("http://example.invalid/any")
	if err != nil {
		t.Fatalf("Default().Get() error = %v", err)
	}
	defer resp.Body.Close()
	body, err := ReadAllLimited(resp.Body, MaxResponseBytes)
	if err != nil {
		t.Fatalf("ReadAllLimited() error = %v", err)
	}
	if string(body) != "swapped" {
		t.Fatalf("body = %q, want %q", body, "swapped")
	}
	if hits != 1 {
		t.Fatalf("fake transport hits = %d, want 1", hits)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDynamicTransportCachesTunedTransport(t *testing.T) {
	first, ok := sharedTransport.current().(*http.Transport)
	if !ok {
		t.Fatalf("current() = %T, want *http.Transport", sharedTransport.current())
	}
	second, ok := sharedTransport.current().(*http.Transport)
	if !ok {
		t.Fatalf("current() = %T, want *http.Transport", sharedTransport.current())
	}
	if second != first {
		t.Fatalf("current() rebuilt transport on hot path, want cached instance")
	}

	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport type = %T, want *http.Transport", http.DefaultTransport)
	}
	swapped := base.Clone()
	http.DefaultTransport = swapped
	t.Cleanup(func() {
		http.DefaultTransport = base
		sharedTransport.current()
	})

	third, ok := sharedTransport.current().(*http.Transport)
	if !ok {
		t.Fatalf("current() = %T, want *http.Transport", sharedTransport.current())
	}
	if third == first || third == swapped {
		t.Fatalf("current() = %v, want fresh clone after http.DefaultTransport swap", third)
	}
}

func TestSharedClientTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		server.Close()
	}()

	client := newClient(sharedTransport, 50*time.Millisecond)
	resp, err := client.Get(server.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatalf("client.Get() error = nil, want timeout")
	}
	if !isTimeout(err) {
		t.Fatalf("client.Get() error = %v, want timeout error", err)
	}
}

func TestDefaultClientHonorsContextTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		server.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	resp, err := Default().Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatalf("Default().Do() error = nil, want context deadline error")
	}
	if !errors.Is(err, context.DeadlineExceeded) && !isTimeout(err) {
		t.Fatalf("Default().Do() error = %v, want deadline exceeded", err)
	}
}

func TestReadAllLimitedOverHTTP(t *testing.T) {
	big := bytes.Repeat([]byte("x"), 8192)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(big)
	}))
	defer server.Close()

	resp, err := Default().Get(server.URL)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	defer resp.Body.Close()
	if _, err := ReadAllLimited(resp.Body, 1024); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("ReadAllLimited() error = %v, want ErrBodyTooLarge", err)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("drain body error = %v", err)
	}
}

func isTimeout(err error) bool {
	var timeoutErr interface{ Timeout() bool }
	if errors.As(err, &timeoutErr) {
		return timeoutErr.Timeout()
	}
	return false
}
