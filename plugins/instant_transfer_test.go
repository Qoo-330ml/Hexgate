package plugins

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
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	"go.uber.org/zap"
)

type fakeCloud115Adapter struct {
	sourceFile        *models.File
	failTransferFor   map[string]error
	downloadURLPrefix string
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

func (f *fakeCloud115Adapter) GetFileInfo(ctx context.Context, accountName, path string) (*models.File, error) {
	f.sourceInfoCalls++
	if f.sourceFile == nil {
		return nil, fmt.Errorf("missing source")
	}
	cp := *f.sourceFile
	cp.Path = path
	return &cp, nil
}

func (f *fakeCloud115Adapter) EnsureDir(ctx context.Context, accountName, dirPath string) (*models.File, error) {
	return &models.File{ID: "dir-" + accountName, Name: dirPath, IsDirFlag: 1, PickCode: "pc-dir-" + accountName}, nil
}

func (f *fakeCloud115Adapter) InstantTransferToAccount(ctx context.Context, opts InstantTransferOptions) (*models.File, error) {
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

func (f *fakeCloud115Adapter) GetDownloadInfo(ctx context.Context, accountName, pathOrPickCode, userAgent string) (*models.DownloadInfo, error) {
	f.downloads = append(f.downloads, accountName+":"+pathOrPickCode)
	prefix := f.downloadURLPrefix
	if prefix == "" {
		prefix = "https://cdn.example.test/"
	}
	return &models.DownloadInfo{
		URL:      prefix + accountName + ".mkv?sig=secret",
		FileName: "movie.mkv",
		PickCode: pathOrPickCode,
		Header:   http.Header{"User-Agent": []string{userAgent}},
	}, nil
}

func TestOrderedGuestEntriesKeepsInputOrder(t *testing.T) {
	guests := []*guestEntry{{name: "g1"}, {name: "g2"}, {name: "g3"}}

	got := orderedGuestEntries(guests)

	if len(got) != len(guests) {
		t.Fatalf("got %d guests, want %d", len(got), len(guests))
	}
	for i, name := range []string{"g1", "g2", "g3"} {
		if got[i].name != name {
			t.Fatalf("guest %d = %q, want %q", i, got[i].name, name)
		}
	}
	if got[0] != guests[0] || got[1] != guests[1] || got[2] != guests[2] {
		t.Fatal("orderedGuestEntries should preserve element order")
	}
}

func TestInstantTransferSuccess(t *testing.T) {
	r := &Redir302{CacheTTL: 1800, InstantTransferDir: "/Hexgate", logger: zap.NewNop()}
	adapter := &fakeCloud115Adapter{sourceFile: &models.File{Name: "movie.mkv", Size: 123, Sha1: "ABC"}}

	result, err := r.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", []*guestEntry{{name: "g1"}}, "media/movie.mkv", "movie.mkv", "SenPlayer")
	if err != nil {
		t.Fatal(err)
	}
	if result.targetURL != "https://cdn.example.test/g1.mkv?sig=secret" {
		t.Fatalf("targetURL = %q", result.targetURL)
	}
	if len(adapter.transfers) != 1 || adapter.transfers[0] != "g1" {
		t.Fatalf("transfers = %v, want [g1]", adapter.transfers)
	}
	if got := adapter.options[0].TargetDir; got != "Hexgate/media" {
		t.Fatalf("TargetDir = %q, want Hexgate/media", got)
	}
}

func TestInstantTransferPickCodeSourceUsesSourceFilenameAndHexgate(t *testing.T) {
	r := &Redir302{CacheTTL: 1800, InstantTransferDir: "/Hexgate", logger: zap.NewNop()}
	adapter := &fakeCloud115Adapter{sourceFile: &models.File{Name: "from-pickcode.mkv", Size: 123, Sha1: "ABC"}}

	result, err := r.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", []*guestEntry{{name: "g1"}}, embyPickCodeCacheValue("abc123"), "", "SenPlayer")
	if err != nil {
		t.Fatal(err)
	}
	if result.targetURL == "" {
		t.Fatal("expected target URL")
	}
	if len(adapter.options) != 1 {
		t.Fatalf("options = %d, want 1", len(adapter.options))
	}
	if got := adapter.options[0].TargetDir; got != "Hexgate" {
		t.Fatalf("TargetDir = %q, want Hexgate", got)
	}
	if got := adapter.options[0].Filename; got != "from-pickcode.mkv" {
		t.Fatalf("Filename = %q, want source filename", got)
	}
}

func TestInstantTransferRetriesNextGuest(t *testing.T) {
	r := &Redir302{CacheTTL: 1800, InstantTransferDir: "/Hexgate", logger: zap.NewNop()}
	adapter := &fakeCloud115Adapter{
		sourceFile:      &models.File{Name: "movie.mkv", Size: 123, Sha1: "ABC"},
		failTransferFor: map[string]error{"g1": fmt.Errorf("quota exceeded")},
	}

	result, err := r.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", []*guestEntry{{name: "g1"}, {name: "g2"}}, "media/movie.mkv", "movie.mkv", "SenPlayer")
	if err != nil {
		t.Fatal(err)
	}
	if result.accountName != "g2" {
		t.Fatalf("accountName = %q, want g2", result.accountName)
	}
	if len(adapter.transfers) != 2 {
		t.Fatalf("transfers = %v, want two attempts", adapter.transfers)
	}
}

func TestInstantTransferCacheHitSkipsTransfer(t *testing.T) {
	r := &Redir302{CacheTTL: 1800, InstantTransferDir: "/Hexgate", logger: zap.NewNop()}
	source := &models.File{Name: "movie.mkv", Size: 123, Sha1: "ABC"}
	cacheKey := instantRedirectCacheKey("media/movie.mkv", source.Size, source.Sha1, "g1")
	r.instantRedirectCache.Store(cacheKey, &instantRedirectCacheEntry{
		downloadURL:   "https://cdn.example.test/cached.mkv?sig=secret",
		expireAt:      time.Now().Add(time.Minute),
		targetPath:    "Hexgate/movie.mkv",
		targetAccount: "g1",
		pickCode:      "pc-g1",
		fileName:      "movie.mkv",
	})
	adapter := &fakeCloud115Adapter{sourceFile: source}

	result, err := r.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", []*guestEntry{{name: "g1"}}, "media/movie.mkv", "movie.mkv", "SenPlayer")
	if err != nil {
		t.Fatal(err)
	}
	if result.trace != "instant cache hit" {
		t.Fatalf("trace = %q, want instant cache hit", result.trace)
	}
	if len(adapter.transfers) != 0 {
		t.Fatalf("unexpected transfers on cache hit: %v", adapter.transfers)
	}
}

func TestInstantTransferForceRefreshReusesPickCode(t *testing.T) {
	r := &Redir302{CacheTTL: 1800, InstantTransferDir: "/Hexgate", logger: zap.NewNop()}
	source := &models.File{Name: "movie.mkv", Size: 123, Sha1: "ABC"}
	cacheKey := instantRedirectCacheKey("media/movie.mkv", source.Size, source.Sha1, "g1")
	r.instantRedirectCache.Store(cacheKey, &instantRedirectCacheEntry{
		downloadURL:   "https://cdn.example.test/old.mkv?sig=old",
		expireAt:      time.Now().Add(time.Minute),
		targetPath:    "Hexgate/movie.mkv",
		targetAccount: "g1",
		pickCode:      "pc-g1",
		fileName:      "movie.mkv",
	})
	adapter := &fakeCloud115Adapter{sourceFile: source}

	result, err := r.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", []*guestEntry{{name: "g1"}}, "media/movie.mkv", "movie.mkv", "SenPlayer", true)
	if err != nil {
		t.Fatal(err)
	}
	if result.trace != "instant refresh ok" {
		t.Fatalf("trace = %q, want instant refresh ok", result.trace)
	}
	if len(adapter.downloads) != 1 || adapter.downloads[0] != "g1:pc-g1" {
		t.Fatalf("downloads = %v, want cached pickCode refresh", adapter.downloads)
	}
	if len(adapter.transfers) != 0 {
		t.Fatalf("unexpected transfer during refresh: %v", adapter.transfers)
	}
}

func TestInstantTransferSourceInfoCacheSkipsSecondLookup(t *testing.T) {
	r := &Redir302{CacheTTL: 1800, InstantTransferDir: "/Hexgate", logger: zap.NewNop()}
	adapter := &fakeCloud115Adapter{sourceFile: &models.File{Name: "movie.mkv", Size: 123, Sha1: "ABC"}}

	if _, err := r.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", []*guestEntry{{name: "g1"}}, "media/movie.mkv", "movie.mkv", "SenPlayer"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", []*guestEntry{{name: "g1"}}, "media/movie.mkv", "movie.mkv", "SenPlayer"); err != nil {
		t.Fatal(err)
	}
	if adapter.sourceInfoCalls != 1 {
		t.Fatalf("sourceInfoCalls = %d, want 1", adapter.sourceInfoCalls)
	}
	if len(adapter.transfers) != 1 {
		t.Fatalf("transfers = %v, want one transfer", adapter.transfers)
	}
}

func TestInstantTransferExpiredURLReusesTargetFile(t *testing.T) {
	r := &Redir302{CacheTTL: 1800, InstantTransferDir: "/Hexgate", logger: zap.NewNop()}
	source := &models.File{Name: "movie.mkv", Size: 123, Sha1: "ABC"}
	cacheKey := instantRedirectCacheKey("media/movie.mkv", source.Size, source.Sha1, "g1")
	r.instantRedirectCache.Store(cacheKey, &instantRedirectCacheEntry{
		downloadURL:   "https://cdn.example.test/old.mkv?sig=secret",
		expireAt:      time.Now().Add(-time.Minute),
		targetPath:    "Hexgate/movie.mkv",
		targetAccount: "g1",
		pickCode:      "pc-g1",
		fileName:      "movie.mkv",
	})
	adapter := &fakeCloud115Adapter{sourceFile: source}

	result, err := r.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", []*guestEntry{{name: "g1"}}, "media/movie.mkv", "movie.mkv", "SenPlayer")
	if err != nil {
		t.Fatal(err)
	}
	if result.trace != "instant file cache hit" {
		t.Fatalf("trace = %q, want instant file cache hit", result.trace)
	}
	if len(adapter.transfers) != 0 {
		t.Fatalf("unexpected transfers when reusing target file: %v", adapter.transfers)
	}
	if len(adapter.downloads) != 1 {
		t.Fatalf("downloads = %v, want one", adapter.downloads)
	}
}

func TestInstantTransferUsesPublicPoolFileAsSource(t *testing.T) {
	sourcePath := "video/movie/华语电影/镖人·风起大漠（2026）/镖人·风起大漠 - 2160p - h265.mkv"
	targetPath := "Hexgate/" + sourcePath
	sourceFile := &models.File{Name: "镖人·风起大漠 - 2160p - h265.mkv", Size: 123, Sha1: "ABC", PickCode: "pc-admin"}
	poolFile := &models.File{Name: sourceFile.Name, Size: sourceFile.Size, Sha1: sourceFile.Sha1, PickCode: "pc-a"}
	base := &fakeCloud115Adapter{sourceFile: sourceFile}
	adapter := &fakeAccountLookupAdapter{
		fakeCloud115Adapter: base,
		files: map[string]*models.File{
			"guest-a|" + targetPath: poolFile,
		},
	}
	r := &Redir302{
		CacheTTL:           1800,
		InstantTransferDir: "/Hexgate",
		guestEntries:       []*guestEntry{{name: "guest-a"}, {name: "guest-b"}},
		logger:             zap.NewNop(),
	}

	result, err := r.getRedirectUrlByInstantTransferWithAdapter(context.Background(), adapter, "admin", []*guestEntry{{name: "guest-b"}}, sourcePath, sourceFile.Name, "SenPlayer")
	if err != nil {
		t.Fatal(err)
	}
	if result.accountName != "guest-b" {
		t.Fatalf("accountName = %q, want guest-b", result.accountName)
	}
	if len(base.options) != 1 {
		t.Fatalf("options = %d, want 1", len(base.options))
	}
	opts := base.options[0]
	if opts.SourceAccount != "guest-a" {
		t.Fatalf("SourceAccount = %q, want guest-a", opts.SourceAccount)
	}
	if opts.SourcePath != targetPath {
		t.Fatalf("SourcePath = %q, want %q", opts.SourcePath, targetPath)
	}
	if opts.TargetDir != "Hexgate/video/movie/华语电影/镖人·风起大漠（2026）" {
		t.Fatalf("TargetDir = %q", opts.TargetDir)
	}
}

func TestQuietInstantTransferSystemLogDisablesOnlySystemLog(t *testing.T) {
	if !instantTransferSystemLogEnabled(context.Background()) {
		t.Fatal("system log should be enabled by default")
	}
	if instantTransferSystemLogEnabled(quietInstantTransferSystemLog(context.Background())) {
		t.Fatal("quiet instant transfer context should disable system log")
	}
}

func TestSummaryInstantTransferLogSkipsNoisySteps(t *testing.T) {
	ctx := summaryInstantTransferLog(context.Background())
	for _, step := range []string{
		"候选小号列表",
		"准备目标目录",
		"秒传开始",
		"获取小号下载链接成功",
	} {
		if !shouldSkipInstantTransferSystemStep(ctx, step) {
			t.Fatalf("expected %q to be skipped in summary mode", step)
		}
	}
	for _, step := range []string{"源账号获取文件信息成功", "秒传成功", "预先准备完成"} {
		if shouldSkipInstantTransferSystemStep(ctx, step) {
			t.Fatalf("summary mode should keep %q", step)
		}
	}
}

func TestInstantTransferSystemLogSkipsConfiguredNoisySteps(t *testing.T) {
	ctx := context.Background()
	for _, step := range []string{
		"候选小号列表",
		"准备目标目录",
		"目标目录可用",
		"秒传开始",
		"快速秒传跳过目标文件检查",
		"秒传需要range校验",
	} {
		if !shouldSkipInstantTransferSystemStep(ctx, step) {
			t.Fatalf("expected %q to be skipped", step)
		}
	}
}

func TestInstantTransferLogDedupesRepeatedSteps(t *testing.T) {
	r := &Redir302{}
	ctx := dedupeInstantTransferLog(summaryInstantTransferLog(context.Background()))
	if !r.shouldLogInstantTransferStep(ctx, "开始预先准备播放链接", "pickcode:abc", "微信小程序") {
		t.Fatal("first log should pass")
	}
	if r.shouldLogInstantTransferStep(ctx, "开始预先准备播放链接", "pickcode:abc", "微信小程序") {
		t.Fatal("duplicate log should be skipped")
	}
}

func TestSHA1RangeFromDownloadURL(t *testing.T) {
	body := "0123456789abcdefghijklmnopqrstuvwxyz"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Range"); got != "bytes=10-15" {
			t.Fatalf("Range = %q, want bytes=10-15", got)
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, body[10:16])
	}))
	defer server.Close()

	got, err := sha1RangeFromDownloadURL(context.Background(), server.Client(), server.URL+"/file?sign=secret", nil, "10-15")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha1.Sum([]byte(body[10:16]))
	want := strings.ToUpper(hex.EncodeToString(sum[:]))
	if got != want {
		t.Fatalf("sha1 = %q, want %q", got, want)
	}
}
