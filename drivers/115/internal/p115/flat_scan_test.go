package p115

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

func TestExportAndWalkAvoidSkimFiles(t *testing.T) {
	var skimCalls, downfilesCalls, downfoldersCalls, flatListCalls int

	origTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	mockRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Path == "/files/file":
			skimCalls++
			return nil, fmt.Errorf("unexpected skimFiles call")
		case req.URL.Path == "/app/chrome/downfiles":
			downfilesCalls++
			return nil, fmt.Errorf("unexpected downfiles call")
		case req.URL.Path == "/files/get_info":
			return jsonHTTPResponse(`{"state":true,"data":[{"cid":"cid_root","n":"每日更新","pc":"pc_root"}]}`), nil
		case req.URL.Path == "/app/chrome/downfolders":
			downfoldersCalls++
			return jsonHTTPResponse(`{"state":true,"data":{"list":[{"fid":"cid_s1","fn":"Season 01","pid":"cid_root"}],"has_next_page":false,"count":1}}`), nil
		case req.URL.Path == "/files":
			flatListCalls++
			if req.URL.Query().Get("show_dir") != "0" {
				t.Errorf("expected show_dir=0, got %q", req.URL.Query().Get("show_dir"))
			}
			return jsonHTTPResponse(`{"state":true,"cid":"cid_root","count":1,"data":[{"fid":"f1","cid":"cid_s1","n":"Show.S01E01.mkv","s":4096,"sha":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","pc":"pc_f1"}]}`), nil
		default:
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
			return nil, nil
		}
	})
	http.DefaultTransport = mockRT

	sdkCli := sdkdriver.New(sdkdriver.WithClient(&http.Client{Transport: mockRT}))
	drv := &Driver115{client: sdkCli, cookie: "UID=1; CID=2; SEID=3; KID=4"}

	// 1. ExportDirTreeEntries uses show_dir=0 + downfolders (0 skimFiles, 0 downfiles)
	entries, err := drv.ExportDirTreeEntries(context.Background(), "cid_root", "/video/每日更新", time.Minute)
	if err != nil {
		t.Fatalf("ExportDirTreeEntries failed: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 1 dir + 1 file, got %+v", entries)
	}
	if entries[0].IsDirFlag != 1 || entries[0].Path != "video/每日更新/Season 01" {
		t.Fatalf("unexpected dir entry: %+v", entries[0])
	}
	if entries[1].Path != "video/每日更新/Season 01/Show.S01E01.mkv" || entries[1].Sha1 != "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" || entries[1].PickCode != "pc_f1" {
		t.Fatalf("unexpected file entry: %+v", entries[1])
	}

	// 2. ExportStrmDirTreeEntries uses show_dir=0 + downfolders (0 skimFiles, 0 downfiles)
	strmEntries, err := drv.ExportStrmDirTreeEntries(context.Background(), "cid_root", "/video/每日更新", time.Minute)
	if err != nil {
		t.Fatalf("ExportStrmDirTreeEntries failed: %v", err)
	}
	if len(strmEntries) != 2 || strmEntries[1].PickCode != "pc_f1" {
		t.Fatalf("unexpected strmEntries: %+v", strmEntries)
	}

	// 3. WalkDownloadDirEntries streams folders + files without skimFiles/downfiles
	var walked []models.File
	if err := drv.WalkDownloadDirEntries(context.Background(), "pc_root", "cid_root", "/video/每日更新", func(f models.File) error {
		walked = append(walked, f)
		return nil
	}); err != nil {
		t.Fatalf("WalkDownloadDirEntries failed: %v", err)
	}
	if len(walked) != 2 || walked[1].Sha1 != "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" {
		t.Fatalf("unexpected walked entries: %+v", walked)
	}

	// 4. DownloadDirs uses show_dir=0 + downfolders without skimFiles/downfiles
	dlEntries, err := drv.DownloadDirs(context.Background(), "pc_root", "cid_root", "/video/每日更新")
	if err != nil {
		t.Fatalf("DownloadDirs failed: %v", err)
	}
	if len(dlEntries) != 2 {
		t.Fatalf("unexpected DownloadDirs entries: %+v", dlEntries)
	}

	if skimCalls != 0 || downfilesCalls != 0 {
		t.Fatalf("expected 0 skimFiles and 0 downfiles calls, got skim=%d downfiles=%d", skimCalls, downfilesCalls)
	}
	if downfoldersCalls != 4 || flatListCalls != 4 {
		t.Fatalf("expected 4 downfolders + 4 flat list calls across 4 ops, got downfolders=%d flat=%d", downfoldersCalls, flatListCalls)
	}
}

func TestFlatScanTypeFilterDirPickCodeCacheAndGetDirByPath(t *testing.T) {
	var getInfoCalls, downfoldersCalls, flatCalls, getIDCalls, searchCalls int
	var lastFileType string

	origTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	mockRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/files/get_info":
			getInfoCalls++
			return jsonHTTPResponse(`{"state":true,"data":[{"cid":"cid_root","n":"每日更新","pc":"pc_root"}]}`), nil
		case "/app/chrome/downfolders":
			downfoldersCalls++
			return jsonHTTPResponse(`{"state":true,"data":{"list":[],"has_next_page":false,"count":0}}`), nil
		case "/files":
			flatCalls++
			lastFileType = req.URL.Query().Get("type")
			return jsonHTTPResponse(`{"state":true,"cid":"cid_root","count":1,"data":[{"fid":"f1","cid":"cid_root","n":"Movie.mkv","s":1024,"sha":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","pc":"pc_f1"}]}`), nil
		case "/files/getid":
			getIDCalls++
			if req.URL.Query().Get("path") == "video/exists" {
				return jsonHTTPResponse(`{"state":true,"id":"cid_exists"}`), nil
			}
			return jsonHTTPResponse(`{"state":true,"id":"0"}`), nil
		case "/files/search":
			searchCalls++
			return nil, fmt.Errorf("GetDirByPath must not call /files/search")
		default:
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
			return nil, nil
		}
	})
	http.DefaultTransport = mockRT

	sdkCli := sdkdriver.New(sdkdriver.WithClient(&http.Client{Transport: mockRT}))
	drv := &Driver115{client: sdkCli, cookie: "UID=1; CID=2; SEID=3; KID=4"}

	// 1. First scan fetches get_info once and passes type=4 to /files
	files, truncated, err := drv.ListFlatFilesWithPathsWithType(context.Background(), "cid_root", "/video/每日更新", 0, 4, nil)
	if err != nil || truncated || len(files) != 1 {
		t.Fatalf("first scan failed: files=%+v truncated=%v err=%v", files, truncated, err)
	}
	if lastFileType != "4" {
		t.Fatalf("expected type=4 query param, got %q", lastFileType)
	}
	if getInfoCalls != 1 {
		t.Fatalf("expected 1 get_info call on cold cache, got %d", getInfoCalls)
	}

	// 2. Second scan of same dirID hits dirPickCodeCache -> 0 additional get_info calls
	if _, _, err := drv.ListFlatFilesWithPathsWithType(context.Background(), "cid_root", "/video/每日更新", 0, 4, nil); err != nil {
		t.Fatalf("second scan failed: %v", err)
	}
	if getInfoCalls != 1 {
		t.Fatalf("expected dirPickCodeCache hit to avoid extra get_info call, got %d", getInfoCalls)
	}

	// 3. GetDirByPath hit caches result; miss only sends 1 /files/getid without /files/search or /files
	dir, err := drv.GetDirByPath(context.Background(), "/video/exists", true)
	if err != nil || dir == nil || dir.ID != "cid_exists" {
		t.Fatalf("expected existing dir cid_exists, got dir=%+v err=%v", dir, err)
	}
	if _, err := drv.GetDirByPath(context.Background(), "/video/exists", true); err != nil {
		t.Fatalf("cached GetDirByPath failed: %v", err)
	}
	if _, err := drv.GetDirByPath(context.Background(), "/video/missing", true); err == nil {
		t.Fatalf("expected error for missing directory")
	}
	if getIDCalls != 2 || searchCalls != 0 {
		t.Fatalf("expected 2 getid calls (1 hit + 1 miss) and 0 search calls, got getid=%d search=%d", getIDCalls, searchCalls)
	}
}

func TestListFilesUses1150PageLimitAndEnforcesPerPageBudget(t *testing.T) {
	cookie := "UID=8822001_A1_1710000000; CID=c1; SEID=s1; KID=k1"
	quotaKey := QuotaKeyForCookie(cookie, "list-1150-test")
	resetBudgetForTest(quotaKey)
	defer resetBudgetForTest(quotaKey)

	var pageCalls atomic.Int32
	mockHTTP := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			call := pageCalls.Add(1)
			q := r.URL.Query()
			if q.Get("limit") != "1150" {
				t.Errorf("expected limit=1150, got %q", q.Get("limit"))
			}
			if call == 1 {
				// Simulate rate-limit cooldown tripping before page 2 is fetched.
				return jsonHTTPResponse(`{"state":true,"cid":"dir_big","count":1151,"offset":0,"limit":1150,"data":[{"fid":"f1","cid":"dir_big","n":"a.mkv","s":10,"pc":"pc1"}]}`), nil
			}
			return jsonHTTPResponse(`{"state":true,"cid":"dir_big","count":1151,"offset":1150,"limit":1150,"data":[{"fid":"f2","cid":"dir_big","n":"b.mkv","s":20,"pc":"pc2"}]}`), nil
		}),
	}
	drv := &Driver115{
		client:      sdkdriver.New(sdkdriver.WithClient(mockHTTP)),
		cookie:      cookie,
		accountName: "list-1150-test",
	}

	files, err := drv.ListFiles(context.Background(), "dir_big")
	if err != nil {
		t.Fatalf("ListFiles failed: %v", err)
	}
	if len(files) != 2 || pageCalls.Load() != 2 {
		t.Fatalf("expected 2 files across 2 pages, got len=%d pages=%d", len(files), pageCalls.Load())
	}
	if snap := GetAccountBudgetSnapshot(quotaKey); snap.Used != 2 {
		t.Fatalf("expected budget Used=2 (charged per page), got %d", snap.Used)
	}

	// Now cap background budget to 1 request (dailyBudget=2 -> 70% cutoff=1) and verify page 2 aborts.
	resetBudgetForTest(quotaKey)
	SetAccountDailyBudget(quotaKey, 2)
	pageCalls.Store(0)
	_, err = drv.ListFiles(context.Background(), "dir_big")
	if !errors.Is(err, ErrDailyBudgetExceeded) {
		t.Fatalf("expected page 2 to abort with ErrDailyBudgetExceeded, got %v", err)
	}
	if pageCalls.Load() != 1 {
		t.Fatalf("expected page 2 not to hit network after budget cutoff, got calls=%d", pageCalls.Load())
	}
}

func TestWalkDownloadDirAndListByPickCodeAbortFallbackOnRateLimitOrBudget(t *testing.T) {
	cookie := "UID=8822002_A1_1710000000; CID=c1; SEID=s1; KID=k1"
	quotaKey := QuotaKeyForCookie(cookie, "abort-fallback-test")
	resetBudgetForTest(quotaKey)
	defer resetBudgetForTest(quotaKey)

	var downfilesCalls, skimCalls atomic.Int32
	mockHTTP := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			u := r.URL.String()
			switch {
			case strings.Contains(u, "/app/chrome/downfolders"):
				return jsonHTTPResponse(`{"state":true,"errno":0,"data":{"has_next_page":false,"count":0,"list":[]}}`), nil
			case strings.Contains(u, "/app/chrome/downfiles"):
				downfilesCalls.Add(1)
				return jsonHTTPResponse(`{"state":true,"errno":0,"data":{"has_next_page":false,"count":0,"list":[]}}`), nil
			case strings.Contains(u, "/files/file"):
				skimCalls.Add(1)
				return jsonHTTPResponse(`{"state":true,"errno":0,"data":[]}`), nil
			case strings.Contains(u, "webapi.115.com/files"):
				return jsonHTTPResponse(`{"state":false,"errno":429,"error":"请求过于频繁"}`), nil
			default:
				return jsonHTTPResponse(`{"state":true}`), nil
			}
		}),
	}
	drv := &Driver115{
		client:      sdkdriver.New(sdkdriver.WithClient(mockHTTP)),
		cookie:      cookie,
		accountName: "abort-fallback-test",
		proxy:       "mock",
		proxyHTTP:   mockHTTP,
	}

	if err := drv.WalkDownloadDirEntries(context.Background(), "a1234567", "1001", "/media", func(models.File) error { return nil }); err == nil {
		t.Fatalf("expected WalkDownloadDirEntries to fail on 429 rate limit")
	}
	if _, err := drv.ListFilesByDirPickCode(context.Background(), "a1234567"); err == nil {
		t.Fatalf("expected ListFilesByDirPickCode to fail on 429 rate limit")
	}
	if downfilesCalls.Load() != 0 || skimCalls.Load() != 0 {
		t.Fatalf("must not fall back to downfiles/skimFiles on rate limit, got downfiles=%d skim=%d", downfilesCalls.Load(), skimCalls.Load())
	}
}

func TestAndroidDownload990001StopsWithoutChromeFallback(t *testing.T) {
	err990001 := sdkdriver.GetErr(990001, `{"state":false,"errno":990001,"error":"请重新登录"}`)
	if !errors.Is(err990001, sdkdriver.ErrNotLogin) {
		t.Fatalf("expected errno 990001 to map to ErrNotLogin, got %v", err990001)
	}
	err99 := sdkdriver.GetErr(99, `{"state":false,"errno":99,"error":"登录已失效"}`)
	if !errors.Is(err99, sdkdriver.ErrNotLogin) {
		t.Fatalf("expected errno 99 to map to ErrNotLogin, got %v", err99)
	}

	drv := &Driver115{}
	var chromeCalls atomic.Int32
	_, err := drv.fetchDownloadInfo(
		context.Background(),
		"pc_dead",
		sdkdriver.UA115Disk,
		func(context.Context, string, string) (*sdkdriver.DownloadInfo, error) {
			return nil, err990001
		},
		func(context.Context, string, string) (*sdkdriver.DownloadInfo, error) {
			chromeCalls.Add(1)
			return &sdkdriver.DownloadInfo{Url: sdkdriver.FileDownloadUrl{Url: "https://cdn.example.test/should-not-run.mkv"}}, nil
		},
	)
	if !errors.Is(err, sdkdriver.ErrNotLogin) {
		t.Fatalf("expected ErrNotLogin from fetchDownloadInfo, got %v", err)
	}
	if chromeCalls.Load() != 0 {
		t.Fatalf("expected 0 Chrome fallback calls on 990001 kickout, got %d", chromeCalls.Load())
	}
}
