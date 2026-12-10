package p115

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/models"
	sdkdriver "github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/sdk"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonHTTPResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json;charset=UTF-8"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestBuildDirPathResolverAndCycleGuard(t *testing.T) {
	folders := []downloadDirFolder{
		{ID: "d_show", Name: "三体 (2023)", ParentID: "d_root"},
		{ID: "d_s1", Name: "Season 01", ParentID: "d_show"},
		// Malformed cycle should never panic or stack-overflow
		{ID: "d_cyc_a", Name: "A", ParentID: "d_cyc_b"},
		{ID: "d_cyc_b", Name: "B", ParentID: "d_cyc_a"},
	}
	resolve := buildDirPathResolver("d_root", "/video/剧集", folders)

	if got := resolve("d_root"); got != "video/剧集" {
		t.Fatalf("root path = %q", got)
	}
	if got := resolve("d_s1"); got != "video/剧集/三体 (2023)/Season 01" {
		t.Fatalf("nested path = %q", got)
	}
	if got := resolve("d_missing"); got != "" {
		t.Fatalf("missing dir should resolve empty, got %q", got)
	}
	// Cycle returns gracefully without infinite recursion
	_ = resolve("d_cyc_a")
}

func TestListFlatFilesWithPathsPaginationFilterAndTruncate(t *testing.T) {
	var listCalls int
	var folderCalls int
	var infoCalls int

	mockClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			u := r.URL.String()
			switch {
			case strings.Contains(u, "/files/get_info"):
				infoCalls++
				return jsonHTTPResponse(`{"state":true,"data":[{"cid":"cid_root","n":"每日更新","pc":"pc_root_dir"}]}`), nil

			case strings.Contains(u, "/app/chrome/downfolders"):
				folderCalls++
				if r.URL.Query().Get("pickcode") != "pc_root_dir" {
					t.Fatalf("unexpected downfolders pickcode: %s", r.URL.Query().Get("pickcode"))
				}
				return jsonHTTPResponse(`{"state":true,"errno":0,"data":{"has_next_page":false,"count":2,"list":[
					{"fid":"cid_show","fn":"此刻的生活","pid":"cid_root"},
					{"fid":"cid_s1","fn":"Season 01","pid":"cid_show"}
				]}}`), nil

			case strings.Contains(u, "webapi.115.com/files"):
				listCalls++
				q := r.URL.Query()
				if q.Get("show_dir") != "0" {
					t.Fatalf("expected show_dir=0, got %q", q.Get("show_dir"))
				}
				if q.Get("limit") != "1150" {
					t.Fatalf("expected limit=1150, got %q", q.Get("limit"))
				}
				if q.Get("cid") != "cid_root" {
					t.Fatalf("expected cid=cid_root, got %q", q.Get("cid"))
				}
				offset := q.Get("offset")
				if offset == "0" {
					return jsonHTTPResponse(`{"state":true,"cid":"cid_root","count":1152,"offset":0,"limit":1150,"data":[
						{"fid":"f1","cid":"cid_s1","n":"S01E01.2160p.HEVC.mkv","s":10000,"pc":"pc_f1","sha":"1111111111111111111111111111111111111111"},
						{"fid":"f2","cid":"cid_s1","n":"poster.jpg","s":500,"pc":"pc_f2","sha":"2222222222222222222222222222222222222222"},
						{"fid":"f3","cid":"cid_root","n":"Dune.2024.4K.mkv","s":20000,"pc":"pc_f3","sha":"3333333333333333333333333333333333333333"}
					]}`), nil
				}
				// Page 2 (offset=1150)
				return jsonHTTPResponse(`{"state":true,"cid":"cid_root","count":1152,"offset":1150,"limit":1150,"data":[
					{"fid":"f4","cid":"cid_s1","n":"S01E02.2160p.HEVC.mkv","s":12000,"pc":"pc_f4","sha":"4444444444444444444444444444444444444444"}
				]}`), nil
			default:
				t.Fatalf("unexpected request URL: %s", u)
				return nil, nil
			}
		}),
	}

	drv := &Driver115{
		client:    sdkdriver.New(sdkdriver.WithClient(mockClient)),
		cookie:    "UID=1; CID=2; SEID=3",
		proxy:     "mock-transport",
		proxyHTTP: mockClient,
	}

	onlyMKV := func(f models.File) bool {
		return strings.EqualFold(filepath.Ext(f.Name), ".mkv")
	}

	// 1. Multi-page scan with extension filter: skips poster.jpg, reconstructs nested paths across 2 pages
	files, truncated, err := drv.ListFlatFilesWithPaths(context.Background(), "cid_root", "/video/每日更新", 10, onlyMKV)
	if err != nil {
		t.Fatalf("ListFlatFilesWithPaths error: %v", err)
	}
	if truncated {
		t.Fatalf("expected truncated=false")
	}
	if len(files) != 3 {
		t.Fatalf("expected 3 mkv files across 2 pages, got %d: %+v", len(files), files)
	}
	if files[0].Path != "video/每日更新/此刻的生活/Season 01/S01E01.2160p.HEVC.mkv" ||
		files[0].Sha1 != "1111111111111111111111111111111111111111" ||
		files[0].PickCode != "pc_f1" {
		t.Fatalf("unexpected file[0]: %+v", files[0])
	}
	if files[1].Path != "video/每日更新/Dune.2024.4K.mkv" {
		t.Fatalf("unexpected file[1]: %+v", files[1])
	}
	if files[2].Path != "video/每日更新/此刻的生活/Season 01/S01E02.2160p.HEVC.mkv" {
		t.Fatalf("unexpected file[2]: %+v", files[2])
	}
	if infoCalls != 1 || folderCalls != 1 || listCalls != 2 {
		t.Fatalf("expected 1 info + 1 downfolders + 2 flat list calls, got info=%d folder=%d list=%d", infoCalls, folderCalls, listCalls)
	}

	// 2. Truncation cap: maxFiles=2 stops after page 1 without fetching page 2 and returns truncated=true
	listCalls = 0
	filesCap, truncatedCap, err := drv.ListFlatFilesWithPaths(context.Background(), "cid_root", "/video/每日更新", 2, onlyMKV)
	if err != nil {
		t.Fatalf("ListFlatFilesWithPaths capped error: %v", err)
	}
	if !truncatedCap || len(filesCap) != 2 || listCalls != 1 {
		t.Fatalf("expected truncated=true, len=2, listCalls=1; got truncated=%v len=%d listCalls=%d", truncatedCap, len(filesCap), listCalls)
	}
}
