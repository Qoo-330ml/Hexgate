package plugins

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/dualdriver"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestExtract115SourceFromStringParsesStorageSTRM(t *testing.T) {
	got := extract115SourceFromString("http://127.0.0.1:2083/strm/api/302?storage=quark-box&path=%2FMovies%2FDune.mkv", "127.0.0.1:2083")
	name, p, ok := embyStorageFromCacheValue(got)
	if !ok || name != "quark-box" || p != "/Movies/Dune.mkv" {
		t.Fatalf("unexpected extracted storage source: got=%q name=%q path=%q ok=%v", got, name, p, ok)
	}
	if _, isPlainPath := embyPathFromCacheValue(got); isPlainPath {
		t.Fatalf("storage cache value should not be treated as plain 115 path: %q", got)
	}
}

func TestRedir302ServeStorageWebDAVProxyProtectsAuth(t *testing.T) {
	var seenAuth string
	var seenRange string
	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/Media/Show.mkv</D:href>
    <D:propstat><D:prop><D:getcontentlength>10</D:getcontentlength><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
		case http.MethodGet:
			seenRange = r.Header.Get("Range")
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "0123456789")
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer davSrv.Close()

	dd, err := dualdriver.NewStorageDualDriver(gcfg.StorageEntry{
		Name:     "dav-cloud",
		Type:     "webdav",
		Enabled:  true,
		BaseURL:  davSrv.URL + "/dav",
		RootPath: "/Media",
		Username: "alice",
		Password: "secret",
	})
	if err != nil {
		t.Fatalf("NewStorageDualDriver failed: %v", err)
	}

	r := &Redir302{
		logger:           zap.NewNop(),
		StandardSTRMHost: "127.0.0.1:2083",
		storageEntries: []*driverEntry{
			{
				dualDriver: dd,
				name:       "dav-cloud",
				configName: "dav-cloud",
			},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:2083/strm/api/302?storage=dav-cloud&path=%2FShow.mkv", nil)
	req.Header.Set("Range", "bytes=0-9")
	rec := httptest.NewRecorder()
	nextCalled := false
	next := caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error {
		nextCalled = true
		return nil
	})

	if err := r.ServeHTTP(rec, req, next); err != nil {
		t.Fatalf("ServeHTTP error: %v", err)
	}
	if nextCalled {
		t.Fatal("expected redir302 to handle storage request instead of passing to next")
	}
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "0123456789" {
		t.Fatalf("expected proxied 206 WebDAV stream, got code=%d body=%q", rec.Code, rec.Body.String())
	}
	if seenAuth == "" || seenRange != "bytes=0-9" {
		t.Fatalf("expected proxied WebDAV auth & range forwarding, auth=%q range=%q", seenAuth, seenRange)
	}
	if rec.Header().Get("Location") != "" {
		t.Fatalf("WebDAV proxy should not redirect Location, got %q", rec.Header().Get("Location"))
	}
}

func TestRedir302ServeStorageOpenListRedirectsCleanly(t *testing.T) {
	openSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 200,
			"data": map[string]any{
				"name":    "Movie.mkv",
				"size":    4096,
				"is_dir":  false,
				"raw_url": "https://cdn.example.com/signed/Movie.mkv",
			},
		})
	}))
	defer openSrv.Close()

	dd, err := dualdriver.NewStorageDualDriver(gcfg.StorageEntry{
		Name:    "quark-ol",
		Type:    "openlist",
		Enabled: true,
		BaseURL: openSrv.URL,
		Token:   "tok",
	})
	if err != nil {
		t.Fatalf("NewStorageDualDriver failed: %v", err)
	}

	r := &Redir302{
		logger:           zap.NewNop(),
		StandardSTRMHost: "127.0.0.1:2083",
		storageEntries: []*driverEntry{
			{
				dualDriver: dd,
				name:       "quark-ol",
				configName: "quark-ol",
			},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:2083/strm/api/302?storage=quark-ol&path=%2FMovie.mkv", nil)
	rec := httptest.NewRecorder()
	if err := r.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error {
		t.Fatal("should not fall through to next")
		return nil
	})); err != nil {
		t.Fatalf("ServeHTTP error: %v", err)
	}
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://cdn.example.com/signed/Movie.mkv" {
		t.Fatalf("expected 302 to OpenList raw_url, got code=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestResolvePlaybackInfoDirectURLAndPrewarmForStorage(t *testing.T) {
	openHits := 0
	openSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openHits++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 200,
			"data": map[string]any{
				"name":    "Movie.mkv",
				"size":    4096,
				"is_dir":  false,
				"raw_url": "https://cdn.example.com/signed/Movie.mkv",
			},
		})
	}))
	defer openSrv.Close()

	openDD, err := dualdriver.NewStorageDualDriver(gcfg.StorageEntry{
		Name:    "quark-ol",
		Type:    "openlist",
		Enabled: true,
		BaseURL: openSrv.URL,
		Token:   "tok",
	})
	if err != nil {
		t.Fatalf("NewStorageDualDriver(openlist) failed: %v", err)
	}

	davSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/Show.mkv</D:href>
    <D:propstat><D:prop><D:getcontentlength>10</D:getcontentlength><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	defer davSrv.Close()

	davDD, err := dualdriver.NewStorageDualDriver(gcfg.StorageEntry{
		Name:     "dav-cloud",
		Type:     "webdav",
		Enabled:  true,
		BaseURL:  davSrv.URL + "/dav",
		Username: "alice",
		Password: "secret",
	})
	if err != nil {
		t.Fatalf("NewStorageDualDriver(webdav) failed: %v", err)
	}

	r := &Redir302{
		logger:           zap.NewNop(),
		StandardSTRMHost: "127.0.0.1:2083",
		storageEntries: []*driverEntry{
			{dualDriver: openDD, name: "quark-ol", configName: "quark-ol"},
			{dualDriver: davDD, name: "dav-cloud", configName: "dav-cloud"},
		},
	}

	directURL, fileName, trace := r.resolvePlaybackInfoDirectURL(
		context.Background(),
		embyStorageCacheValue("quark-ol", "/Movie.mkv"),
		nil,
		"127.0.0.1",
		"Infuse/8",
		nil,
		false,
	)
	if directURL != "https://cdn.example.com/signed/Movie.mkv" || fileName != "Movie.mkv" || trace != "openlist" {
		t.Fatalf("unexpected openlist direct URL result: url=%q file=%q trace=%q", directURL, fileName, trace)
	}

	proxyURL, proxyFile, proxyTrace := r.resolvePlaybackInfoDirectURL(
		context.Background(),
		embyStorageCacheValue("dav-cloud", "/Show.mkv"),
		nil,
		"127.0.0.1",
		"Infuse/8",
		nil,
		false,
	)
	if proxyURL != "" || proxyFile != "Show.mkv" || proxyTrace != "storage_proxy" {
		t.Fatalf("expected webdav proxy mode to preserve STRM URL, got url=%q file=%q trace=%q", proxyURL, proxyFile, proxyTrace)
	}

	beforeHits := openHits
	r.runPrewarmEmbyRedirectURL(
		context.Background(),
		"item-openlist-1",
		embyStorageCacheValue("quark-ol", "/Movie.mkv"),
		nil,
		"127.0.0.1",
		"Infuse/8",
		nil,
	)
	if openHits != beforeHits+1 {
		t.Fatalf("expected prewarm to hit OpenList storage directly once, delta=%d", openHits-beforeHits)
	}
}
