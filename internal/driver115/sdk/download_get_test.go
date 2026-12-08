package sdk

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/httpx"
)

func TestDownloadInfoGetWithContextReturnsBody(t *testing.T) {
	const payload = "exported-dir-tree"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != UA115Disk {
			t.Errorf("User-Agent = %q, want %q", got, UA115Disk)
		}
		if got := r.Header.Get("Cookie"); got != "UID=1; CID=2" {
			t.Errorf("Cookie = %q, want %q", got, "UID=1; CID=2")
		}
		_, _ = w.Write([]byte(payload))
	}))
	defer server.Close()

	header := http.Header{}
	header.Set("User-Agent", UA115Disk)
	header.Set("Cookie", "UID=1; CID=2")
	info := &DownloadInfo{Url: FileDownloadUrl{Url: server.URL}, Header: header}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reader, err := info.GetWithContext(ctx)
	if err != nil {
		t.Fatalf("GetWithContext() error = %v", err)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read body error = %v", err)
	}
	if string(body) != payload {
		t.Fatalf("body = %q, want %q", body, payload)
	}
}

func TestDownloadInfoGetRejectsOversizedBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer server.Close()

	info := &DownloadInfo{Url: FileDownloadUrl{Url: server.URL}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	reader, err := info.getWithLimit(ctx, 4)
	if err == nil {
		t.Fatalf("getWithLimit() error = nil, want size limit error")
	}
	if !errors.Is(err, httpx.ErrBodyTooLarge) {
		t.Fatalf("getWithLimit() error = %v, want ErrBodyTooLarge", err)
	}
	if reader != nil {
		t.Fatalf("getWithLimit() reader = %v, want nil", reader)
	}
}

func TestDownloadInfoGetWithContextHonorsCanceledContext(t *testing.T) {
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

	info := &DownloadInfo{Url: FileDownloadUrl{Url: server.URL}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	reader, err := info.GetWithContext(ctx)
	if err == nil {
		t.Fatalf("GetWithContext() error = nil, want timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("GetWithContext() error = %v, want deadline exceeded", err)
	}
	if reader != nil {
		t.Fatalf("GetWithContext() reader = %v, want nil", reader)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("GetWithContext() blocked %v, want prompt return", elapsed)
	}
}

// nil ctx 不能静默降级为 Background（那会失去时长上界）：应退回默认整体超时。
func TestDownloadInfoGetWithLimitAppliesDefaultTimeoutForNilContext(t *testing.T) {
	previous := downloadRequestTimeout
	downloadRequestTimeout = 100 * time.Millisecond
	t.Cleanup(func() { downloadRequestTimeout = previous })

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

	info := &DownloadInfo{Url: FileDownloadUrl{Url: server.URL}}

	start := time.Now()
	// 显式传 nil ctx 正是本用例要覆盖的输入。
	reader, err := info.getWithLimit(nil, 1024) //nolint:staticcheck
	if err == nil {
		t.Fatalf("getWithLimit(nil) error = nil, want default timeout error")
	}
	if reader != nil {
		t.Fatalf("getWithLimit(nil) reader = %v, want nil", reader)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("getWithLimit(nil) blocked %v, want prompt return via default timeout", elapsed)
	}
}

func TestDownloadInfoGetWithLimitAcceptsNilContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("payload"))
	}))
	defer server.Close()

	info := &DownloadInfo{Url: FileDownloadUrl{Url: server.URL}}
	reader, err := info.getWithLimit(nil, 1024) //nolint:staticcheck
	if err != nil {
		t.Fatalf("getWithLimit(nil) error = %v", err)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read body error = %v", err)
	}
	if string(body) != "payload" {
		t.Fatalf("body = %q, want %q", body, "payload")
	}
}
