package main

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/models"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
	"go.uber.org/zap"
)

type fakeCloud115Adapter struct {
	sourceFile        *models.File
	failTransferFor   map[string]error
	downloadURLPrefix string
	downloadSuffix    string
	transfers         []string
	options           []InstantTransferOptions
	downloads         []string
	sourceInfoCalls   int
}

type fakeAccountLookupAdapter struct {
	*fakeCloud115Adapter
	files map[string]*models.File
}

func (f *fakeAccountLookupAdapter) GetAccountFileInfo(_ context.Context, accountName, path string) (*models.File, error) {
	file := f.files[accountName+"|"+clean115Path(path)]
	if file == nil {
		return nil, fmt.Errorf("not found")
	}
	cp := *file
	return &cp, nil
}

func (f *fakeCloud115Adapter) GetFileInfo(_ context.Context, _ string, path string) (*models.File, error) {
	f.sourceInfoCalls++
	if f.sourceFile == nil {
		return nil, fmt.Errorf("missing source")
	}
	cp := *f.sourceFile
	cp.Path = path
	return &cp, nil
}

func (f *fakeCloud115Adapter) EnsureDir(_ context.Context, accountName, dirPath string) (*models.File, error) {
	return &models.File{ID: "dir-" + accountName, Name: dirPath, IsDirFlag: 1, PickCode: "pc-dir-" + accountName}, nil
}

func (f *fakeCloud115Adapter) InstantTransferToAccount(_ context.Context, opts InstantTransferOptions) (*models.File, error) {
	f.transfers = append(f.transfers, opts.TargetAccount)
	f.options = append(f.options, opts)
	if err := f.failTransferFor[opts.TargetAccount]; err != nil {
		return nil, err
	}
	return &models.File{
		ID:       "file-" + opts.TargetAccount,
		Name:     opts.Filename,
		Size:     opts.Size,
		Sha1:     opts.Sha1,
		PickCode: "pc-" + opts.TargetAccount,
		Path:     clean115Path(opts.TargetDir + "/" + opts.Filename),
	}, nil
}

func (f *fakeCloud115Adapter) GetDownloadInfo(_ context.Context, accountName, pathOrPickCode, userAgent string) (*models.DownloadInfo, error) {
	f.downloads = append(f.downloads, accountName+":"+pathOrPickCode)
	prefix := f.downloadURLPrefix
	if prefix == "" {
		prefix = "https://cdn.example.test/"
	}
	return &models.DownloadInfo{
		URL:      prefix + accountName + ".mkv" + f.downloadSuffix,
		FileName: "movie.mkv",
		PickCode: pathOrPickCode,
		Header:   http.Header{"User-Agent": []string{userAgent}},
	}, nil
}

func TestInstantTransferSuccessAndPickCode(t *testing.T) {
	p := NewPlugin115(t.TempDir(), zap.NewNop())
	defer p.Close()
	p.cacheTTL = 1800

	adapter := &fakeCloud115Adapter{sourceFile: &models.File{Name: "from-pickcode.mkv", Size: 123, Sha1: "ABC"}}
	res, err := p.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", []*poolGuestEntry{{name: "g1"}}, "media/movie.mkv", "movie.mkv", "SenPlayer")
	if err != nil {
		t.Fatal(err)
	}
	if res.targetURL != "https://cdn.example.test/g1.mkv" || res.accountName != "g1" {
		t.Fatalf("unexpected instant transfer result: %+v", res)
	}
	if len(adapter.transfers) != 1 || adapter.options[0].TargetDir != "Hexgate/media" {
		t.Fatalf("unexpected transfer options: %+v", adapter.options)
	}

	resPC, err := p.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", []*poolGuestEntry{{name: "g1"}}, pickCodeRefPrefix+"abc123", "", "SenPlayer")
	if err != nil {
		t.Fatal(err)
	}
	if resPC.targetURL == "" || adapter.options[1].TargetDir != "Hexgate" || adapter.options[1].Filename != "from-pickcode.mkv" {
		t.Fatalf("unexpected pickcode instant transfer: opts=%+v", adapter.options[1])
	}
}

func TestInstantTransferRetriesPublicPoolAndForceRefresh(t *testing.T) {
	p := NewPlugin115(t.TempDir(), zap.NewNop())
	defer p.Close()
	p.cacheTTL = 1800

	adapter := &fakeAccountLookupAdapter{
		fakeCloud115Adapter: &fakeCloud115Adapter{
			sourceFile:      &models.File{ID: "src-1", Name: "movie.mkv", Size: 123, Sha1: "ABC"},
			failTransferFor: map[string]error{"g1": fmt.Errorf("quota exceeded")},
		},
		files: map[string]*models.File{
			"g2|Hexgate/media/movie.mkv": {ID: "g2-file", Name: "movie.mkv", Size: 123, Sha1: "ABC", PickCode: "pc-g2"},
		},
	}

	guests := []*poolGuestEntry{{name: "g1"}, {name: "g2"}}
	res, err := p.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", guests, "media/movie.mkv", "movie.mkv", "SenPlayer")
	if err != nil {
		t.Fatal(err)
	}
	if res.accountName != "g2" || len(adapter.transfers) != 1 || adapter.transfers[0] != "g1" {
		t.Fatalf("expected g1 fail then g2 target hit, got account=%s transfers=%v", res.accountName, adapter.transfers)
	}

	// Same UA & not forced -> cache hit without second GetDownloadInfo call.
	prevDownloads := len(adapter.downloads)
	resHit, err := p.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", []*poolGuestEntry{{name: "g2"}}, "media/movie.mkv", "movie.mkv", "SenPlayer")
	if err != nil || !resHit.cacheHit || len(adapter.downloads) != prevDownloads {
		t.Fatalf("expected instant redirect cache hit, got %+v err=%v", resHit, err)
	}

	// Forced refresh reuses cached pickcode via GetDownloadInfo without re-transferring.
	prevTransfers := len(adapter.transfers)
	resForce, err := p.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", []*poolGuestEntry{{name: "g2"}}, "media/movie.mkv", "movie.mkv", "SenPlayer", true)
	if err != nil || resForce.trace != "instant refresh unchanged" || len(adapter.transfers) != prevTransfers {
		t.Fatalf("expected force refresh reuse without re-transfer, got %+v err=%v", resForce, err)
	}
}

func TestSHA1RangeFromDownloadURL(t *testing.T) {
	payload := []byte("0123456789abcdef")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=2-5" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "2345")
	}))
	defer srv.Close()

	got, err := sha1RangeFromDownloadURL(context.Background(), srv.Client(), srv.URL, http.Header{"User-Agent": []string{"SenPlayer"}}, "2-5")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha1.Sum(payload[2:6])
	want := strings.ToUpper(hex.EncodeToString(sum[:]))
	if got != want {
		t.Fatalf("sha1 range = %q, want %q", got, want)
	}
}

func TestDownloadCacheTTLAndSafetyMargin(t *testing.T) {
	now := time.Unix(1794000000, 0)
	p := &Plugin115{cacheTTL: 1800}

	urlFor := func(offset time.Duration) string {
		return "https://cdnfhnfile.115.com/abc/movie.mkv?t=" + strconv.FormatInt(now.Add(offset).Unix(), 10)
	}
	if got := p.downloadCacheTTL(urlFor(5*24*time.Hour), now); got != maxDownloadCacheTTL {
		t.Fatalf("5d URL TTL = %v, want %v", got, maxDownloadCacheTTL)
	}
	if got := p.downloadCacheTTL(urlFor(3*time.Hour), now); got != 3*time.Hour-36*time.Minute {
		t.Fatalf("3h URL TTL = %v, want %v", got, 3*time.Hour-36*time.Minute)
	}
	if got := p.downloadCacheTTL(urlFor(30*time.Minute), now); got != 24*time.Minute {
		t.Fatalf("30m URL TTL = %v, want %v", got, 24*time.Minute)
	}
	if got := p.downloadCacheTTL(urlFor(-time.Minute), now); got != shortDownloadCacheTTL {
		t.Fatalf("expired URL TTL = %v, want %v", got, shortDownloadCacheTTL)
	}
	if got := p.downloadCacheTTL("https://cdn.example.test/no-t.mkv", now); got != 1800*time.Second {
		t.Fatalf("no-t URL TTL = %v, want 1800s", got)
	}
}

func TestGuestCleanupFilesOldestFirst(t *testing.T) {
	files := []models.File{
		{ID: "dir", Name: "dir", IsDirFlag: 1, Size: 999, ModTime: 1},
		{ID: "f2", Size: 400, CreateTime: 200},
		{ID: "f1", Size: 300, CreateTime: 100},
		{ID: "f3", Size: 500, CreateTime: 300},
	}
	selected := guestCleanupFiles(files, 1200, 600)
	if len(selected) != 2 || selected[0].ID != "f1" || selected[1].ID != "f2" {
		t.Fatalf("expected oldest files [f1, f2], got %+v", selected)
	}
}

func TestResolveRedirectSharedSurvivesCancelAndRotatesCookies(t *testing.T) {
	p := NewPlugin115(t.TempDir(), zap.NewNop())
	defer p.Close()
	p.cacheTTL = 300

	var callsA, callsB atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once

	entryA := &poolDriverEntry{
		instanceID: "115-a",
		name:       "acct-a",
		configName: "acct-a",
		downloadInfoWithUAFunc: func(_ context.Context, pickCode, _ string) (*models.DownloadInfo, error) {
			callsA.Add(1)
			startOnce.Do(func() {
				close(started)
				<-release
			})
			return &models.DownloadInfo{URL: "https://cdn.example.test/a.mkv?t=1", FileName: "movie.mkv", PickCode: pickCode}, nil
		},
	}
	entryB := &poolDriverEntry{
		instanceID: "115-b",
		name:       "acct-b",
		configName: "acct-b",
		downloadInfoWithUAFunc: func(_ context.Context, pickCode, _ string) (*models.DownloadInfo, error) {
			callsB.Add(1)
			return &models.DownloadInfo{URL: "https://cdn.example.test/b.mkv?t=2", FileName: "movie.mkv", PickCode: pickCode}, nil
		},
	}
	p.driverEntries = []*poolDriverEntry{entryA, entryB}

	ctx1, cancel1 := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var res1 *redirectResolveResult
	wg.Add(1)
	go func() {
		defer wg.Done()
		res1 = p.redirectBy115PickCode(ctx1, "pc123", entryA, "Infuse/8")
	}()

	<-started
	var res2 *redirectResolveResult
	wg.Add(1)
	go func() {
		defer wg.Done()
		res2 = p.redirectBy115PickCode(context.Background(), "pc123", entryA, "Infuse/8")
	}()
	time.Sleep(15 * time.Millisecond)
	cancel1()
	close(release)
	wg.Wait()

	if res1 == nil || res1.trace != "canceled" {
		t.Fatalf("expected caller 1 canceled cleanly, got %+v", res1)
	}
	if res2 == nil || res2.url != "https://cdn.example.test/a.mkv?t=1" {
		t.Fatalf("expected caller 2 to receive shared result, got %+v", res2)
	}
	if callsA.Load() != 1 {
		t.Fatalf("expected singleflight callsA = 1, got %d", callsA.Load())
	}

	// Expired t=1 triggers synchronous ForceRefresh rotation to entryB.
	resForce := p.redirectBy115PickCode(context.Background(), "pc123", entryA, "Infuse/8", true)
	if resForce == nil || resForce.accountName != "acct-b" || resForce.url != "https://cdn.example.test/b.mkv?t=2" || callsB.Load() != 1 {
		t.Fatalf("expected ForceRefresh rotation to acct-b, got %+v callsB=%d", resForce, callsB.Load())
	}
}

func TestSecurityBlockAutoDisablesRuntimeCookieAndReportsTelemetry(t *testing.T) {
	p := NewPlugin115(t.TempDir(), zap.NewNop())
	defer p.Close()

	blocked := &poolDriverEntry{
		instanceID: "115-blocked",
		name:       "blocked-acct",
		configName: "blocked-acct",
		cookie:     "COOKIE-BAD",
		downloadInfoWithUAFunc: func(_ context.Context, _, _ string) (*models.DownloadInfo, error) {
			return nil, errors.New("访问的URL可能对网站造成安全威胁")
		},
	}
	healthy := &poolDriverEntry{
		instanceID: "115-good",
		name:       "good-acct",
		configName: "good-acct",
		cookie:     "COOKIE-GOOD",
		downloadInfoWithUAFunc: func(_ context.Context, pc, _ string) (*models.DownloadInfo, error) {
			return &models.DownloadInfo{URL: "https://cdn.example.test/good.mkv?sig=1", FileName: "good.mkv", PickCode: pc}, nil
		},
	}
	p.driverEntries = []*poolDriverEntry{blocked, healthy}

	res, err := p.ResolvePoolStream(context.Background(), vfsplugin.StreamRequest{
		InstanceID: "115-blocked",
		PickCode:   "pc999",
		UserAgent:  "Infuse/8",
	})
	if err != nil {
		t.Fatalf("expected failover to healthy cookie, got err=%v", err)
	}
	if res.Account != "good-acct" || len(res.DisabledInstances) != 1 || res.DisabledInstances[0] != "115-blocked" {
		t.Fatalf("unexpected failover/disabled telemetry: %+v", res)
	}
	if len(p.driverEntries) != 1 || p.driverEntries[0].name != "good-acct" {
		t.Fatalf("expected blocked cookie removed from pool, got %+v", p.driverEntries)
	}
}

func TestUDSPoolRoundTripPersonalUserKeyAndInvalidate(t *testing.T) {
	sock := filepath.Join("/tmp", fmt.Sprintf("hg-115-pool-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sock) })

	stateDir := t.TempDir()
	plug := NewPlugin115(stateDir, zap.NewNop())
	defer plug.Close()

	ln, srv, err := vfsplugin.StartUDS(sock, plug)
	if err != nil {
		t.Fatalf("StartUDS error: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	client := vfsplugin.NewClient(sock)
	ctx := context.Background()

	if err := client.SyncStreamPool(ctx, vfsplugin.StreamPoolConfig{
		CacheTTLSec:        300,
		StickyTTLSec:       3600,
		TransferMode:       "on",
		InstantTransferDir: "/Hexgate",
		SeedPickCodes:      map[string]string{"Movies/Demo.mkv": "pc-demo"},
		Extra:              map[string]any{"skip_login_check": true},
		Instances: []vfsplugin.InstanceConfig{
			{
				ID:      "115-main-1",
				Name:    "main-1",
				Type:    "115",
				Enabled: true,
				Token:   "UID=1; CID=2; SEID=3; KID=4;",
				Extra:   map[string]any{"role": "main"},
			},
			{
				ID:      "115-personal-42",
				Name:    "user42-guest",
				Type:    "115",
				Enabled: true,
				Token:   "UID=5; CID=6; SEID=7; KID=8;",
				Extra:   map[string]any{"role": "personal"},
			},
		},
		UserKeyMap: map[string]string{
			"uk-42": "115-personal-42",
		},
	}); err != nil {
		t.Fatalf("SyncStreamPool failed: %v", err)
	}

	// Verify personal guest routing + pickcode cache seed + URL cache round-trip over UDS.
	plug.poolMu.Lock()
	plug.driverEntries[0].downloadInfoWithUAFunc = func(_ context.Context, pc, ua string) (*models.DownloadInfo, error) {
		return &models.DownloadInfo{
			URL:      fmt.Sprintf("https://cdn.example.test/%s.mkv?ua=%s", pc, ua),
			FileName: "Demo.mkv",
			PickCode: pc,
			Header:   http.Header{"User-Agent": []string{ua}},
		}, nil
	}
	plug.transferMode = "off"
	plug.poolMu.Unlock()

	if g := plug.pickGuestForUserKey("uk-42"); g == nil || g.configName != "user42-guest" {
		t.Fatalf("expected opaque UserKey mapped personal guest, got %+v", g)
	}

	res1, err := client.ResolvePoolStream(ctx, vfsplugin.StreamRequest{
		Ref:       "/Movies/Demo.mkv",
		ClientIP:  "192.168.1.50",
		UserAgent: "Infuse/8",
		UserKey:   "uk-42",
	})
	if err != nil || res1.Ref != "pc-demo" || res1.CacheHit {
		t.Fatalf("expected seeded pickcode uncached resolve, got res=%+v err=%v", res1, err)
	}

	resHit, err := client.ResolvePoolStream(ctx, vfsplugin.StreamRequest{
		Ref:       "/Movies/Demo.mkv",
		ClientIP:  "192.168.1.50",
		UserAgent: "Infuse/8",
		UserKey:   "uk-42",
	})
	if err != nil || !resHit.CacheHit || resHit.URL != res1.URL {
		t.Fatalf("expected cached resolve over UDS, got res=%+v err=%v", resHit, err)
	}

	leaseResp, err := client.TouchStreamLease(ctx, vfsplugin.StreamLeaseRequest{
		Account:   "main-1",
		SourceKey: "path:Movies/Demo.mkv",
		ClientIP:  "192.168.1.50",
		UserAgent: "Infuse/8",
		TTLSec:    10,
	})
	if err != nil || !leaseResp.OK || !plug.hasActivePlaybackForAccount("main-1") {
		t.Fatalf("expected active playback lease via UDS, got %+v err=%v", leaseResp, err)
	}

	invResp, err := client.InvalidateStreamCache(ctx, vfsplugin.StreamInvalidateRequest{Ref: "Movies/Demo.mkv"})
	if err != nil || invResp.Removed < 1 {
		t.Fatalf("expected cache invalidation over UDS, got %+v err=%v", invResp, err)
	}
}

type fakeCoPlayDriver struct {
	listFilesPreCopy  [][]models.File
	listFilesPostCopy [][]models.File
	copied            bool
	copyCalls         []string
}

func (f *fakeCoPlayDriver) ListFiles(_ context.Context, _ string) ([]models.File, error) {
	lists := f.listFilesPreCopy
	if f.copied {
		lists = f.listFilesPostCopy
	}
	if len(lists) == 0 {
		return nil, nil
	}
	files := lists[0]
	if f.copied {
		f.listFilesPostCopy = f.listFilesPostCopy[1:]
	} else {
		f.listFilesPreCopy = f.listFilesPreCopy[1:]
	}
	return files, nil
}

func (f *fakeCoPlayDriver) GetFileByPath(_ context.Context, _ string) (*models.File, error) {
	return &models.File{ID: "source-id", Name: "movie.mkv", Size: 1024, Sha1: "same-sha1", PickCode: "source-pc"}, nil
}

func (f *fakeCoPlayDriver) MakeDir(context.Context, string, string) (*models.File, error) {
	return &models.File{ID: "target-dir-id"}, nil
}

func (f *fakeCoPlayDriver) Copy(_ context.Context, _ string, fileIDs ...string) error {
	f.copyCalls = append(f.copyCalls, strings.Join(fileIDs, ","))
	f.copied = true
	return nil
}

func (f *fakeCoPlayDriver) Rename(context.Context, string, string) error { return nil }
func (f *fakeCoPlayDriver) Delete(context.Context, ...string) error      { return nil }

func TestEnsureCoPlayCopySkipsExistingMatches(t *testing.T) {
	p := NewPlugin115(t.TempDir(), zap.NewNop())
	defer p.Close()
	p.coPlayCopyDir = "同播复制缓存"

	entry := &poolDriverEntry{name: "guest-a"}
	source := &models.File{ID: "source-id", Name: "movie.mkv", Size: 1024, Sha1: "same-sha1", PickCode: "source-pc"}
	fake := &fakeCoPlayDriver{
		listFilesPreCopy: [][]models.File{
			{{ID: "coplay-root-id", Name: "同播复制缓存", IsDirFlag: 1}},
			{{ID: "target-dir-id", Name: "library", IsDirFlag: 1}},
			{{ID: "old-copy-id", Name: "movie 复制1.mkv", Size: 1024, Sha1: "same-sha1", PickCode: "old-pc"}},
		},
		listFilesPostCopy: [][]models.File{
			{
				{ID: "old-copy-id", Name: "movie 复制1.mkv", Size: 1024, Sha1: "same-sha1", PickCode: "old-pc"},
				{ID: "new-copy-id", Name: "movie 复制2.mkv", Size: 1024, Sha1: "same-sha1", PickCode: "new-pc"},
			},
		},
	}
	clonePath, copied, err := p.ensureCoPlayCopyWithDriver(context.Background(), entry, fake, "library/movie.mkv", 2, source)
	if err != nil {
		t.Fatal(err)
	}
	if clonePath != "同播复制缓存/library/movie 复制2.mkv" {
		t.Fatalf("unexpected clone path: %q", clonePath)
	}
	if copied == nil || copied.ID != "new-copy-id" {
		t.Fatalf("expected new copied file, got %#v", copied)
	}
	if len(fake.copyCalls) != 1 || fake.copyCalls[0] != "source-id" {
		t.Fatalf("expected source file to be copied once, got %#v", fake.copyCalls)
	}
}

func TestUDSPoolResolveLatencyP99(t *testing.T) {
	sock := filepath.Join("/tmp", fmt.Sprintf("hg-115-bench-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sock) })

	plug := NewPlugin115(t.TempDir(), zap.NewNop())
	defer plug.Close()
	plug.poolMu.Lock()
	plug.transferMode = "off"
	plug.driverEntries = []*poolDriverEntry{{
		instanceID: "115-bench",
		name:       "bench-1",
		configName: "bench-1",
		downloadInfoWithUAFunc: func(_ context.Context, pc, ua string) (*models.DownloadInfo, error) {
			return &models.DownloadInfo{
				URL:      "https://cdn.example.test/" + pc + ".mkv?t=1999999999",
				FileName: "bench.mkv",
				PickCode: pc,
				Header:   http.Header{"User-Agent": []string{ua}},
			}, nil
		},
	}}
	plug.poolMu.Unlock()

	ln, srv, err := vfsplugin.StartUDS(sock, plug)
	if err != nil {
		t.Fatalf("StartUDS error: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	client := vfsplugin.NewClient(sock)
	ctx := context.Background()
	req := vfsplugin.StreamRequest{PickCode: "pc-bench", ClientIP: "10.0.0.2", UserAgent: "Infuse/8"}
	if _, err := client.ResolvePoolStream(ctx, req); err != nil {
		t.Fatalf("warmup resolve error: %v", err)
	}

	const N = 200
	durations := make([]time.Duration, 0, N)
	for i := 0; i < N; i++ {
		start := time.Now()
		res, err := client.ResolvePoolStream(ctx, req)
		durations = append(durations, time.Since(start))
		if err != nil || !res.CacheHit {
			t.Fatalf("iter %d failed: res=%+v err=%v", i, res, err)
		}
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p50 := durations[N/2]
	p95 := durations[(N*95)/100]
	p99 := durations[(N*99)/100]
	t.Logf("UDS cached ResolvePoolStream latency (N=%d): p50=%v p95=%v p99=%v", N, p50, p95, p99)
	if p99 > 5*time.Millisecond {
		t.Fatalf("expected cached UDS p99 <= 5ms, got %v", p99)
	}
}
