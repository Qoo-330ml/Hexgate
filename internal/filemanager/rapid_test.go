package filemanager

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
)

type fakeRapidDriver struct {
	file         *vfs.File
	dir          *vfs.File
	children     []vfs.File
	rapidCalls   int
	rangeKey     string
	rangeValue   string
	requireRange bool
	downloadURL  string
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func (f *fakeRapidDriver) GetFileInfo(context.Context, string) (*vfs.File, error) {
	if f.file == nil {
		return nil, fmt.Errorf("missing file")
	}
	cp := *f.file
	return &cp, nil
}

func (f *fakeRapidDriver) GetFileByPathFresh(context.Context, string) (*vfs.File, error) {
	if f.dir == nil {
		return nil, fmt.Errorf("missing dir")
	}
	cp := *f.dir
	return &cp, nil
}

func (f *fakeRapidDriver) ListFiles(context.Context, string) ([]vfs.File, error) {
	return append([]vfs.File(nil), f.children...), nil
}

func (f *fakeRapidDriver) RapidUploadBySHA1(_ context.Context, _ string, name string, size int64, sha string, key string, value string) (*vfs.File, error) {
	f.rapidCalls++
	f.rangeKey = key
	f.rangeValue = value
	if f.requireRange && key == "" {
		return nil, &vfs.RapidUploadRangeRequiredError{SignKey: "key", SignCheck: "2-5"}
	}
	return &vfs.File{Name: name, Size: size, Sha1: sha, PickCode: "created"}, nil
}

func (f *fakeRapidDriver) DownloadInfoWithUA(context.Context, string, string) (*vfs.DownloadInfo, error) {
	return &vfs.DownloadInfo{URL: f.downloadURL}, nil
}

func TestRapidTransferUsesRangeSHA1WhenRequired(t *testing.T) {
	body := "0123456789"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") != "bytes=2-5" {
			t.Fatalf("Range = %q", r.Header.Get("Range"))
		}
		return &http.Response{
			StatusCode: http.StatusPartialContent,
			Body:       io.NopCloser(strings.NewReader(body[2:6])),
			Header:     make(http.Header),
		}, nil
	})}

	source := &fakeRapidDriver{
		file:        &vfs.File{ID: "source", Name: "movie.mkv", Size: 10, Sha1: "ABC", PickCode: "pc"},
		downloadURL: "https://cdn.example.test/file",
	}
	target := &fakeRapidDriver{dir: &vfs.File{ID: "target", IsDirFlag: 1}, requireRange: true}

	result, err := RapidTransfer(context.Background(), source, target, "source", "", client)
	if err != nil {
		t.Fatal(err)
	}
	if result.File == nil || target.rapidCalls != 2 || target.rangeKey != "key" {
		t.Fatalf("unexpected result=%+v calls=%d key=%q", result, target.rapidCalls, target.rangeKey)
	}
	sum := sha1.Sum([]byte(body[2:6]))
	want := strings.ToUpper(hex.EncodeToString(sum[:]))
	if target.rangeValue != want {
		t.Fatalf("range SHA1 = %q, want %q", target.rangeValue, want)
	}
}

func TestRapidTransferReusesMatchingTargetFile(t *testing.T) {
	source := &fakeRapidDriver{file: &vfs.File{ID: "source", Name: "movie.mkv", Size: 10, Sha1: "ABC", PickCode: "pc"}}
	target := &fakeRapidDriver{
		dir:      &vfs.File{ID: "target", IsDirFlag: 1},
		children: []vfs.File{{ID: "existing", Name: "movie.mkv", Size: 10, Sha1: "abc"}},
	}

	result, err := RapidTransfer(context.Background(), source, target, "source", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Existed || target.rapidCalls != 0 {
		t.Fatalf("result=%+v calls=%d", result, target.rapidCalls)
	}
}

func TestRapidTransferDoesNotRequirePickCodeWithoutRangeChallenge(t *testing.T) {
	source := &fakeRapidDriver{file: &vfs.File{ID: "source", Name: "movie.mkv", Size: 10, Sha1: "ABC"}}
	target := &fakeRapidDriver{dir: &vfs.File{ID: "target", IsDirFlag: 1}}

	result, err := RapidTransfer(context.Background(), source, target, "source", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.File == nil || target.rapidCalls != 1 {
		t.Fatalf("result=%+v calls=%d", result, target.rapidCalls)
	}
}

func TestRapidTransferRequiresPickCodeForRangeChallenge(t *testing.T) {
	source := &fakeRapidDriver{file: &vfs.File{ID: "source", Name: "movie.mkv", Size: 10, Sha1: "ABC"}}
	target := &fakeRapidDriver{dir: &vfs.File{ID: "target", IsDirFlag: 1}, requireRange: true}

	_, err := RapidTransfer(context.Background(), source, target, "source", "", nil)
	if err == nil || !strings.Contains(err.Error(), "缺少 PickCode") {
		t.Fatalf("err = %v", err)
	}
}

// client 为 nil 时 RangeSHA1 必须落在 httpx.Default() 上（而不是无超时的 http.DefaultClient），
// 同时保持既有的默认 UA/Referer 与 Range 头。
func TestRangeSHA1FallsBackToSharedClient(t *testing.T) {
	body := "0123456789"
	var gotRange, gotUA, gotReferer string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange = r.Header.Get("Range")
		gotUA = r.Header.Get("User-Agent")
		gotReferer = r.Header.Get("Referer")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(body[2:6]))
	}))
	defer server.Close()

	source := &fakeRapidDriver{downloadURL: server.URL}
	got, err := RangeSHA1(context.Background(), source, "pick-code", "2-5", nil)
	if err != nil {
		t.Fatalf("RangeSHA1() error = %v", err)
	}
	sum := sha1.Sum([]byte(body[2:6]))
	if want := strings.ToUpper(hex.EncodeToString(sum[:])); got != want {
		t.Fatalf("RangeSHA1() = %q, want %q", got, want)
	}
	if gotRange != "bytes=2-5" {
		t.Fatalf("Range header = %q, want %q", gotRange, "bytes=2-5")
	}
	if gotUA != ua115Disk {
		t.Fatalf("User-Agent = %q, want %q", gotUA, ua115Disk)
	}
	if gotReferer != "https://115.com/" {
		t.Fatalf("Referer = %q, want %q", gotReferer, "https://115.com/")
	}
}

func TestRangeSHA1RejectsUnexpectedStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	if _, err := RangeSHA1(context.Background(), &fakeRapidDriver{downloadURL: server.URL}, "pick-code", "0-3", nil); err == nil ||
		!strings.Contains(err.Error(), "range 请求返回状态码 403") {
		t.Fatalf("err = %v, want status error", err)
	}
}
