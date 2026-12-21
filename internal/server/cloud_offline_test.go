package server

import (
	"bytes"
	"context"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/subscription"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestOfflineTaskMatchesNormalizedMagnetInfoHash(t *testing.T) {
	hash := "8f6a95db64ac7d8b5f8351a5f1eea720308aa8a2"
	fullMagnet := "magnet:?xt=urn:btih:8F6A95DB64AC7D8B5F8351A5F1EEA720308AA8A2&dn=%5BGM-Team%5D+Demo&tr=http%3A%2F%2Ftracker.example%2Fannounce"
	stripped115URL := "magnet:?xt=urn:btih:" + hash

	// 115 strips &dn= / &tr= from task_lists[].url; matching must still succeed via info_hash.
	if !offlineTaskMatches("offline-12345", fullMagnet, hash, stripped115URL) {
		t.Fatalf("expected full magnet with trackers to match 115 stripped task by info_hash")
	}
	// Matching via returned taskID = info_hash even when rawURL differs.
	if !offlineTaskMatches(hash, "", hash, "") {
		t.Fatalf("expected taskID info_hash to match task info_hash")
	}
	// Base32 BTIH magnet should match lowercase hex info_hash from 115.
	rawHashBytes, _ := hex.DecodeString("0123456789abcdef0123456789abcdef01234567")
	b32Hash := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(rawHashBytes)
	if !offlineTaskMatches("", "magnet:?xt=urn:btih:"+b32Hash+"&dn=demo", "0123456789abcdef0123456789abcdef01234567", "") {
		t.Fatalf("expected base32 magnet (%s) to match hex info_hash", b32Hash)
	}
	// Non-matching info_hash must not match.
	if offlineTaskMatches(hash, fullMagnet, "0000000000000000000000000000000000000000", "magnet:?xt=urn:btih:0000000000000000000000000000000000000000") {
		t.Fatalf("different info_hash must not match")
	}
	// ED2K exact URL match still works.
	ed2k := "ed2k://|file|Demo.mkv|12345|ABCDEF|/"
	if !offlineTaskMatches("offline-99", ed2k, "", ed2k) {
		t.Fatalf("expected ed2k exact URL match")
	}
	// Empty taskID and rawURL must never falsely match an arbitrary task.
	if offlineTaskMatches("", "", hash, stripped115URL) {
		t.Fatalf("empty taskID and rawURL must not match arbitrary tasks")
	}
}

func TestFirstReturnedOfflineHashAndExistedError(t *testing.T) {
	respStrings := &vfsplugin.ActionResponse{
		OK:   true,
		Data: map[string]any{"hashes": []string{"0123456789ABCDEF0123456789ABCDEF01234567"}},
	}
	if got := firstReturnedOfflineHash(respStrings); got != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("unexpected hash from []string: %q", got)
	}

	respAny := &vfsplugin.ActionResponse{
		OK:   true,
		Data: map[string]any{"hashes": []any{"", "fedcba9876543210fedcba9876543210fedcba98"}},
	}
	if got := firstReturnedOfflineHash(respAny); got != "fedcba9876543210fedcba9876543210fedcba98" {
		t.Fatalf("unexpected hash from []any: %q", got)
	}

	if !isOfflineTaskExistedError(errors.New("offline download add: offline task existed")) {
		t.Fatal("expected ErrOfflineTaskExisted string to match")
	}
	if !isOfflineTaskExistedError(errors.New(`{"state":false,"errcode":10008,"error_msg":"任务已经存在"}`)) {
		t.Fatal("expected errcode 10008 JSON string to match")
	}
	if !isOfflineTaskExistedError(errors.New(`{"state":false,"error_msg":"任务已存在，请勿输入重复的链接地址","errno":0,"errtype":""}`)) {
		t.Fatal("expected errno 0 任务已存在 JSON string to match")
	}
	if isOfflineTaskExistedError(errors.New("offline download add: invalid download link")) {
		t.Fatal("invalid download link must not match existed error")
	}
}

func TestSourceSearchPublicAnimeTorrentAllowsCloudOfflineButPTBlocked(t *testing.T) {
	cfg := &gcfg.Config{}
	cfg.Cookies.MainCookies = []gcfg.CookieEntry{
		{Name: "主号115", Enabled: true, Cookie: "UID=1_A1_1;CID=c;SEID=s"},
	}

	free := 0.0
	srcStub := &stubSearchSourceCatalog{
		sources: []subscription.SourceInstanceDescriptor{
			{ID: "anime-mikan", Name: "蜜柑计划", PluginType: "anime", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch}},
			{ID: "anime-custom", Name: "自定义动漫", PluginType: "anime", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch}},
			{ID: "pt-mteam", Name: "M-Team", PluginType: "pt", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch}},
		},
		results: map[string]*vfsplugin.SourceItemsResponse{
			"anime-mikan": {
				Items: []vfsplugin.SourceItem{{
					ExternalID:     "mikan-1",
					SourceKind:     "torrent",
					Provider:       "mikan",
					Category:       "anime",
					Title:          "[LoliHouse] 遮天 - 194 [WebRip 1080p HEVC-10bit AAC]",
					DownloadURL:    "https://mikanani.me/Download/20261216/0123456789abcdef0123456789abcdef01234567.torrent",
					InfoHash:       "0123456789abcdef0123456789abcdef01234567",
					DownloadFactor: &free,
				}},
			},
			"anime-custom": {
				Items: []vfsplugin.SourceItem{{
					ExternalID:     "custom-1",
					SourceKind:     "torrent",
					Provider:       "my-custom-label",
					Category:       "anime",
					Title:          "[CustomSub] 遮天 - 195 [WebRip 1080p HEVC-10bit AAC]",
					DownloadURL:    "https://custom.example.test/195.torrent",
					InfoHash:       "1111222233334444555566667777888899990000",
					DownloadFactor: &free,
				}},
			},
			"pt-mteam": {
				Items: []vfsplugin.SourceItem{{
					ExternalID:     "pt-1",
					SourceKind:     "torrent",
					Provider:       "mteam",
					Category:       "tv",
					Title:          "遮天 S01E194 2160p WEB-DL-PTGroup",
					DownloadURL:    "https://pt.example.com/download.php?id=1&passkey=SECRET",
					InfoHash:       "fedcba9876543210fedcba9876543210fedcba98",
					DownloadFactor: &free,
				}},
			},
		},
		lastReq: map[string]vfsplugin.SourceSearchRequest{},
	}

	delStub := &stubSearchDelivery{
		offlineSupport: map[string]bool{"主号115": true},
	}
	deps := &sourceSearchDeps{
		cfg:      cfg,
		sources:  srcStub,
		delivery: delStub,
	}

	r := newSourceSearchTestRouter(t, deps)

	// 1. Search exposes cloud_offline for Mikan & custom-label anime torrents, NOT for PT torrent.
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sources/search", bytes.NewBufferString(`{"query":"遮天"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", rec.Code, rec.Body.String())
	}
	var searchResp struct {
		Items []activeSearchResultItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &searchResp); err != nil {
		t.Fatalf("unmarshal search resp: %v", err)
	}
	var mikanItem, customAnimeItem, ptItem *activeSearchResultItem
	for i := range searchResp.Items {
		it := &searchResp.Items[i]
		switch it.SourceInstanceID {
		case "anime-mikan":
			mikanItem = it
		case "anime-custom":
			customAnimeItem = it
		case "pt-mteam":
			ptItem = it
		}
	}
	if mikanItem == nil || customAnimeItem == nil || ptItem == nil {
		t.Fatalf("expected mikan, custom anime and pt items, got %+v", searchResp.Items)
	}
	hasAction := func(actions []string, want string) bool {
		for _, a := range actions {
			if a == want {
				return true
			}
		}
		return false
	}
	if !hasAction(mikanItem.Actions, "cloud_offline") {
		t.Fatalf("expected Mikan torrent with InfoHash to expose cloud_offline action, got %v", mikanItem.Actions)
	}
	if !hasAction(customAnimeItem.Actions, "cloud_offline") {
		t.Fatalf("expected custom-label anime torrent with InfoHash to expose cloud_offline action, got %v", customAnimeItem.Actions)
	}
	if hasAction(ptItem.Actions, "cloud_offline") {
		t.Fatalf("PT torrent must NOT expose cloud_offline action, got %v", ptItem.Actions)
	}

	// 2. Dispatching cloud_offline on custom-label anime torrent works even when client omits plugin_type.
	customPayload := *customAnimeItem
	customPayload.PluginType = ""
	dispatchBody, _ := json.Marshal(map[string]any{
		"action":     "cloud_offline",
		"storage_id": "主号115",
		"item":       customPayload,
	})
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/api/sources/dispatch", bytes.NewReader(dispatchBody)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected custom anime cloud_offline dispatch 200, got %d: %s", rec2.Code, rec2.Body.String())
	}
	wantMagnet := "magnet:?xt=urn:btih:1111222233334444555566667777888899990000"
	if delStub.lastOffline == nil || delStub.lastOffline.URL != wantMagnet {
		t.Fatalf("expected synthesized magnet %q, got %+v", wantMagnet, delStub.lastOffline)
	}

	// 3. Direct cloud_offline dispatch on PT torrent must be rejected (HTTP 400) without triggering lazy payload unlock.
	delStub.lastOffline = nil
	ptDispatchBody, _ := json.Marshal(map[string]any{
		"action":     "cloud_offline",
		"storage_id": "主号115",
		"item":       ptItem,
	})
	rec3 := httptest.NewRecorder()
	r.ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/api/sources/dispatch", bytes.NewReader(ptDispatchBody)))
	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("expected PT torrent cloud_offline dispatch 400, got %d: %s", rec3.Code, rec3.Body.String())
	}
	if delStub.lastOffline != nil {
		t.Fatalf("PT torrent must never reach SubmitCloudOffline, got %+v", delStub.lastOffline)
	}

	// 4. Spoofing plugin_type="anime", provider="mikan", source_kind="" on a PT item with payload_token must STILL be blocked.
	spoofedPT := *ptItem
	spoofedPT.PluginType = "anime"
	spoofedPT.Provider = "mikan"
	spoofedPT.SourceKind = ""
	spoofBody, _ := json.Marshal(map[string]any{
		"action":     "cloud_offline",
		"storage_id": "主号115",
		"item":       spoofedPT,
	})
	rec4 := httptest.NewRecorder()
	r.ServeHTTP(rec4, httptest.NewRequest(http.MethodPost, "/api/sources/dispatch", bytes.NewReader(spoofBody)))
	if rec4.Code != http.StatusBadRequest {
		t.Fatalf("expected spoofed PT cloud_offline dispatch 400, got %d: %s", rec4.Code, rec4.Body.String())
	}
	if delStub.lastOffline != nil {
		t.Fatalf("spoofed PT item must never leak passkey or reach SubmitCloudOffline, got %+v", delStub.lastOffline)
	}
}

type stubOfflineListActionDriver struct {
	pages      map[int][]cloudOffline115Task
	calls      map[int]int
	totalCalls int
	sawBG      bool
}

func (s *stubOfflineListActionDriver) ExecuteAction(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	if actionID != "offline_list" {
		return nil, fmt.Errorf("unexpected action %s", actionID)
	}
	if vfs.IsBackgroundPriority(ctx) {
		s.sawBG = true
	}
	page, _ := params["page"].(int)
	if s.calls == nil {
		s.calls = make(map[int]int)
	}
	s.calls[page]++
	s.totalCalls++
	return &vfsplugin.ActionResponse{
		OK: true,
		Data: map[string]any{
			"tasks": s.pages[page],
		},
	}, nil
}

func TestCheck115CloudOfflineSharedSnapshotCache(t *testing.T) {
	page1 := make([]cloudOffline115Task, 20)
	for i := 0; i < 20; i++ {
		page1[i] = cloudOffline115Task{
			InfoHash: fmt.Sprintf("%040x", i+1),
			Status:   1,
			Percent:  50,
			Name:     fmt.Sprintf("Task-%d", i+1),
		}
	}
	page1[0].Status = 2
	page1[0].Percent = 100
	page2 := []cloudOffline115Task{
		{
			InfoHash: fmt.Sprintf("%040x", 99),
			Status:   2,
			Percent:  100,
			Name:     "Task-99",
		},
	}

	drv := &stubOfflineListActionDriver{
		pages: map[int][]cloudOffline115Task{
			1: page1,
			2: page2,
		},
	}
	now := time.Now()
	cache := newCloudOffline115ListCache(25 * time.Second)
	cache.nowFn = func() time.Time { return now }

	// Check 5 different tasks on page 1: must trigger only 1 offline_list(page=1) call total.
	for i := 1; i <= 5; i++ {
		hash := fmt.Sprintf("%040x", i)
		st, err := check115CloudOfflineWithCache(context.Background(), drv, "main-115", hash, "", cache)
		if err != nil {
			t.Fatalf("check task %d failed: %v", i, err)
		}
		wantState := "running"
		if i == 1 {
			wantState = "completed"
		}
		if st.State != wantState {
			t.Fatalf("task %d expected state=%s, got %+v", i, wantState, st)
		}
	}
	if drv.totalCalls != 1 || drv.calls[1] != 1 {
		t.Fatalf("expected exactly 1 page-1 call across 5 checks, got total=%d calls=%v", drv.totalCalls, drv.calls)
	}
	if !drv.sawBG {
		t.Fatalf("expected offline_list call to carry BackgroundPriority")
	}

	// Check task on page 2 + an unknown pending task: page 1 is cached, page 2 is fetched once
	// and marks snapshot exhausted (len<20), so the pending task makes 0 extra calls.
	st99, err := check115CloudOfflineWithCache(context.Background(), drv, "main-115", fmt.Sprintf("%040x", 99), "", cache)
	if err != nil || st99.State != "completed" {
		t.Fatalf("expected task 99 completed, got %+v err=%v", st99, err)
	}
	stPending, err := check115CloudOfflineWithCache(context.Background(), drv, "main-115", fmt.Sprintf("%040x", 999), "", cache)
	if err != nil || stPending.State != "pending" {
		t.Fatalf("expected task 999 pending, got %+v err=%v", stPending, err)
	}
	if drv.totalCalls != 2 || drv.calls[1] != 1 || drv.calls[2] != 1 {
		t.Fatalf("expected 1 page-1 + 1 page-2 call total, got total=%d calls=%v", drv.totalCalls, drv.calls)
	}

	// Invalidation (e.g. after SubmitCloudOffline) forces a fresh fetch.
	cache.invalidate("main-115")
	if _, err := check115CloudOfflineWithCache(context.Background(), drv, "main-115", fmt.Sprintf("%040x", 1), "", cache); err != nil {
		t.Fatalf("post-invalidate check failed: %v", err)
	}
	if drv.calls[1] != 2 {
		t.Fatalf("expected page-1 refresh after invalidate, got calls=%v", drv.calls)
	}

	// TTL expiry also forces a fresh fetch.
	now = now.Add(30 * time.Second)
	if _, err := check115CloudOfflineWithCache(context.Background(), drv, "main-115", fmt.Sprintf("%040x", 1), "", cache); err != nil {
		t.Fatalf("post-TTL check failed: %v", err)
	}
	if drv.calls[1] != 3 {
		t.Fatalf("expected page-1 refresh after TTL expiry, got calls=%v", drv.calls)
	}
}

func TestServerListShareFilesCachesStatic115AndSingleflights(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	cache := &serverStaticShareListCache{
		entries: make(map[string]cachedServerShareList),
		nowFn:   func() time.Time { return now },
	}

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once

	url115 := "https://115.com/s/sw3cache01?password=1234"
	fetch115 := func(context.Context) ([]subscription.ShareFileEntry, string, error) {
		n := calls.Add(1)
		if n == 1 {
			startOnce.Do(func() { close(started) })
			<-release
		}
		return []subscription.ShareFileEntry{
			{ID: "f1", Name: "Demo.S01E01.mkv", Path: "/Demo.S01E01.mkv", Size: 100},
		}, "Demo 115", nil
	}

	// 1. Concurrent cold requests coalesce via singleflight -> 1 live call total.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			entries, title, err := listShareFilesWithCache(context.Background(), cache, "115-main", "115", url115, "1234", fetch115)
			if err != nil || title != "Demo 115" || len(entries) != 1 {
				errs <- fmt.Errorf("unexpected result: entries=%+v title=%q err=%v", entries, title, err)
				return
			}
			// Mutate returned slice to verify defensive copy.
			entries[0].Name = "MUTATED"
		}()
	}
	<-started
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 coalesced live call for 4 concurrent 115 share_list requests, got %d", calls.Load())
	}

	// 2. Subsequent call hits cache with intact defensive copy (including mirror domains sharing share_code).
	entries, title, err := listShareFilesWithCache(context.Background(), cache, "115-main", "115", url115, "1234", fetch115)
	if err != nil || title != "Demo 115" || len(entries) != 1 || entries[0].Name != "Demo.S01E01.mkv" {
		t.Fatalf("unexpected cached result: entries=%+v title=%q err=%v", entries, title, err)
	}
	entriesCDN, titleCDN, errCDN := listShareFilesWithCache(context.Background(), cache, "115-alt", "115", "https://115cdn.com/s/SW3CACHE01?password=1234", "1234", fetch115)
	if errCDN != nil || titleCDN != "Demo 115" || len(entriesCDN) != 1 || entriesCDN[0].Name != "Demo.S01E01.mkv" {
		t.Fatalf("unexpected mirror cached result: entries=%+v title=%q err=%v", entriesCDN, titleCDN, errCDN)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected cache hit across 115 mirror domains (still 1 live call), got %d", calls.Load())
	}

	// 3. Explicit bypass context forces a live refresh.
	_, _, err = listShareFilesWithCache(subscription.WithBypassStaticShareCache(context.Background()), cache, "115-main", "115", url115, "1234", fetch115)
	if err != nil || calls.Load() != 2 {
		t.Fatalf("expected bypass context to trigger live call (2), got calls=%d err=%v", calls.Load(), err)
	}

	// 4. Transient rate-limit error is NOT cached.
	var errCalls atomic.Int32
	urlErr := "https://115.com/s/sw3transient?password=9999"
	fetchErr := func(context.Context) ([]subscription.ShareFileEntry, string, error) {
		errCalls.Add(1)
		return nil, "", vfsplugin.NewError(vfsplugin.ErrCodeRateLimited, "115 rate limit")
	}
	_, _, _ = listShareFilesWithCache(context.Background(), cache, "115-main", "115", urlErr, "9999", fetchErr)
	_, _, _ = listShareFilesWithCache(context.Background(), cache, "115-main", "115", urlErr, "9999", fetchErr)
	if errCalls.Load() != 2 {
		t.Fatalf("transient rate-limit error must not be cached, got %d calls", errCalls.Load())
	}

	// 5. ErrShareExpired IS negatively cached for 30m.
	var expCalls atomic.Int32
	urlExp := "https://115.com/s/sw3expired?password=0000"
	fetchExp := func(context.Context) ([]subscription.ShareFileEntry, string, error) {
		expCalls.Add(1)
		return nil, "", subscription.ErrShareExpired
	}
	_, _, err1 := listShareFilesWithCache(context.Background(), cache, "115-main", "115", urlExp, "0000", fetchExp)
	_, _, err2 := listShareFilesWithCache(context.Background(), cache, "115-main", "115", urlExp, "0000", fetchExp)
	if !errors.Is(err1, subscription.ErrShareExpired) || !errors.Is(err2, subscription.ErrShareExpired) || expCalls.Load() != 1 {
		t.Fatalf("expected ErrShareExpired negatively cached (1 call), got calls=%d err1=%v err2=%v", expCalls.Load(), err1, err2)
	}

	// 6. Mutable provider (quark) is never cached.
	var quarkCalls atomic.Int32
	fetchQuark := func(context.Context) ([]subscription.ShareFileEntry, string, error) {
		quarkCalls.Add(1)
		return nil, "Quark", nil
	}
	_, _, _ = listShareFilesWithCache(context.Background(), cache, "quark-1", "quark", "https://pan.quark.cn/s/abc", "", fetchQuark)
	_, _, _ = listShareFilesWithCache(context.Background(), cache, "quark-1", "quark", "https://pan.quark.cn/s/abc", "", fetchQuark)
	if quarkCalls.Load() != 2 {
		t.Fatalf("mutable quark provider must bypass static 115 cache, got %d calls", quarkCalls.Load())
	}
}

func TestOfflineTaskMatchesED2KHashAndMultiLineSplit(t *testing.T) {
	ed2kHash := "8dd8de383f11aaea9d818587c21665ea"
	ed2kURL := "ed2k://|file|Dr.STONE.S00E03.2160p.mkv|2912345678|8DD8DE383F11AAEA9D818587C21665EA|/"
	otherURL := "ed2k://|file|Dr.STONE.S01E01.2160p.mkv|1512345678|11111111111111111111111111111111|/"

	if got := extractED2KHash(ed2kURL); got != ed2kHash {
		t.Fatalf("extractED2KHash = %q, want %q", got, ed2kHash)
	}
	if got := extractOfflineURLHash(ed2kURL); got != ed2kHash {
		t.Fatalf("extractOfflineURLHash = %q, want %q", got, ed2kHash)
	}

	// 115 returns 32-char lowercase hex hash in offline_add data.hashes for ED2K links.
	resp := &vfsplugin.ActionResponse{
		OK:   true,
		Data: map[string]any{"hashes": []any{strings.ToUpper(ed2kHash)}},
	}
	if got := firstReturnedOfflineHash(resp); got != ed2kHash {
		t.Fatalf("firstReturnedOfflineHash(ED2K) = %q, want %q", got, ed2kHash)
	}

	// Match via ED2K info_hash even if taskURL differs in encoding or taskID is placeholder.
	if !offlineTaskMatches("offline-placeholder", ed2kURL, ed2kHash, "") {
		t.Fatalf("expected ed2k rawURL to match 115 task by 32-char info_hash")
	}
	if !offlineTaskMatches(ed2kHash, "", ed2kHash, "") {
		t.Fatalf("expected ed2k taskID hash to match 115 task info_hash")
	}
	if offlineTaskMatches(ed2kHash, ed2kURL, "11111111111111111111111111111111", otherURL) {
		t.Fatalf("different ed2k hash must not match")
	}

	lines := splitOfflineURLs("  " + ed2kURL + "\r\n\n" + otherURL + "  \n")
	if len(lines) != 2 || lines[0] != ed2kURL || lines[1] != otherURL {
		t.Fatalf("splitOfflineURLs = %#v, want 2 clean lines", lines)
	}
}
