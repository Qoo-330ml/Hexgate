package plugins

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"
)

func TestAdminCacheEndpointsRejectExternalAndProxiedRequests(t *testing.T) {
	r := newCacheInvalidationTestRedir()

	cases := []struct {
		name       string
		method     string
		path       string
		remoteAddr string
		xff        string
		wantCode   int
	}{
		{"external dump", http.MethodGet, "/admin/strm-cache", "203.0.113.10:5555", "", http.StatusForbidden},
		{"external load", http.MethodPost, "/admin/strm-cache-load", "203.0.113.10:5555", "", http.StatusForbidden},
		{"external invalidate", http.MethodPost, "/admin/cache/invalidate", "203.0.113.10:5555", "", http.StatusForbidden},
		{"loopback with XFF rejected", http.MethodGet, "/admin/strm-cache", "127.0.0.1:5555", "203.0.113.10", http.StatusForbidden},
		{"direct loopback dump allowed", http.MethodGet, "/admin/strm-cache", "127.0.0.1:5555", "", http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://127.0.0.1:2083"+tc.path, strings.NewReader(`{"all":true}`))
			req.RemoteAddr = tc.remoteAddr
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}
			rec := httptest.NewRecorder()
			if err := r.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error {
				t.Fatal("next should not be called")
				return nil
			})); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.wantCode {
				t.Fatalf("got status %d, want %d", rec.Code, tc.wantCode)
			}
			if tc.wantCode == http.StatusOK && rec.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Fatalf("admin dump must not set wildcard CORS header, got %q", rec.Header().Get("Access-Control-Allow-Origin"))
			}
		})
	}
}

func TestCDNCookieJarDoesNotLeak115CookiesToExternalHosts(t *testing.T) {
	client := newCDNHTTPClient("UID=secret; CID=secret; SEID=secret", "")
	u115, _ := neturl.Parse("https://cdnfhnfile.115.com/video.mkv")
	if got := client.Jar.Cookies(u115); len(got) == 0 {
		t.Fatal("expected 115 cookies for 115.com host")
	}
	uEvil, _ := neturl.Parse("https://evil.example.com/steal")
	if got := client.Jar.Cookies(uEvil); len(got) != 0 {
		t.Fatalf("115 cookies leaked to external host: %+v", got)
	}
}

func TestEmbyStreamRequiresValidTokenAndBlocksUnauthenticated302(t *testing.T) {
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/emby/Users/Me":
			if req.Header.Get("X-Emby-Token") == "valid-user-token" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"Id":"real-user-id"}`))
				return
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		case "/emby/Users/admin-uid/Items/42":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"MediaSources":[{"Id":"ms-42","Path":"http://hexgate.local:2083/strm/api/302?path=media%2Fmovie.mkv"}]}`))
			return
		case "/emby/videos/42/stream.mkv":
			http.Error(w, "emby unauthorized", http.StatusUnauthorized)
			return
		default:
			http.NotFound(w, req)
		}
	}))
	defer embySrv.Close()

	r := &Redir302{
		CacheTTL:         1800,
		EmbyURL:          embySrv.URL,
		EmbyAPIKey:       "admin-secret",
		EmbyUserID:       "admin-uid",
		StandardSTRMHost: "hexgate.local:2083",
		logger:           zap.NewNop(),
	}
	r.embyPathCache.Store("emby:42", "media/movie.mkv")
	r.downloadCache.Store("media/movie.mkv|ua=Infuse/8", &downloadURLCacheEntry{
		url:       "https://cdnfhnfile.115.com/movie.mkv?t=9999999999",
		expiresAt: time.Now().Add(time.Minute),
		fileName:  "movie.mkv",
	})
	cacheKey := pathDownloadCacheKey("media/movie.mkv", "192.0.2.1", opaqueUserKey("real-user-id"), "Infuse/8", false)
	r.downloadCache.Store(cacheKey, &downloadURLCacheEntry{
		url:       "https://cdnfhnfile.115.com/movie.mkv?t=9999999999",
		expiresAt: time.Now().Add(time.Minute),
		fileName:  "movie.mkv",
	})

	// Unauthenticated request must NOT receive 302; proxied to Emby -> 401.
	unauthReq := httptest.NewRequest(http.MethodGet, "http://hexgate.local/emby/videos/42/stream.mkv", nil)
	unauthReq.Header.Set("User-Agent", "Infuse/8")
	unauthRec := httptest.NewRecorder()
	if err := r.ServeHTTP(unauthRec, unauthReq, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error { return nil })); err != nil {
		t.Fatal(err)
	}
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated stream, got %d (loc=%q)", unauthRec.Code, unauthRec.Header().Get("Location"))
	}

	// Authenticated user request succeeds with 302.
	authReq := httptest.NewRequest(http.MethodGet, "http://hexgate.local/emby/videos/42/stream.mkv?api_key=valid-user-token", nil)
	authReq.Header.Set("User-Agent", "Infuse/8")
	authRec := httptest.NewRecorder()
	if err := r.ServeHTTP(authRec, authReq, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error { return nil })); err != nil {
		t.Fatal(err)
	}
	if authRec.Code != http.StatusFound {
		t.Fatalf("expected 302 for authenticated stream, got %d", authRec.Code)
	}
}

func TestExternalSTRMRequiresSignatureOrEmbyAuth(t *testing.T) {
	r := &Redir302{
		CacheTTL:         1800,
		StandardSTRMHost: "hexgate.local:2083",
		logger:           zap.NewNop(),
	}
	r.downloadCache.Store(pickCodeDownloadCacheKey("pc1", "Infuse/8"), &downloadURLCacheEntry{
		url:       "https://cdnfhnfile.115.com/a.mkv?t=9999999999",
		expiresAt: time.Now().Add(time.Minute),
		fileName:  "a.mkv",
	})

	// External unsigned -> 403.
	req := httptest.NewRequest(http.MethodGet, "http://hexgate.local:2083/strm/api/302?pickcode=pc1", nil)
	req.RemoteAddr = "203.0.113.9:1234"
	req.Header.Set("User-Agent", "Infuse/8")
	rec := httptest.NewRecorder()
	if err := r.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error { return nil })); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unsigned external STRM request, got %d", rec.Code)
	}

	// External signed -> 302.
	signed := r.signSTRMURL("http://hexgate.local:2083/strm/api/302?pickcode=pc1", "")
	sreq := httptest.NewRequest(http.MethodGet, signed, nil)
	sreq.RemoteAddr = "203.0.113.9:1234"
	sreq.Header.Set("User-Agent", "Infuse/8")
	srec := httptest.NewRecorder()
	if err := r.ServeHTTP(srec, sreq, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error { return nil })); err != nil {
		t.Fatal(err)
	}
	if srec.Code != http.StatusFound {
		t.Fatalf("expected 302 for signed external STRM request, got %d", srec.Code)
	}
}

func TestMultiVersionPlaybackInfoRewritesOnlyMatchingSource(t *testing.T) {
	body := []byte(`{"MediaSources":[
		{"Id":"ms-1080","Path":"http://hexgate.local:2083/strm/api/302?pickcode=pc1080"},
		{"Id":"ms-4k","Path":"http://hexgate.local:2083/strm/api/302?pickcode=pc4k"}
	]}`)

	src := extractPlaybackInfo115SourceForMediaSource(body, "hexgate.local:2083", "ms-4k")
	if src != "pickcode:pc4k" {
		t.Fatalf("expected pickcode:pc4k for ms-4k, got %q", src)
	}
	rewritten, changed := rewritePlaybackInfoMatchingSTRMURLsToDirectURL(body, "hexgate.local:2083", src, "https://cdn.example/4k.mkv")
	if !changed {
		t.Fatal("expected rewrite to change matching MediaSource")
	}
	var parsed struct {
		MediaSources []struct {
			ID   string `json:"Id"`
			Path string `json:"Path"`
		} `json:"MediaSources"`
	}
	if err := json.Unmarshal(rewritten, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.MediaSources[0].Path != "http://hexgate.local:2083/strm/api/302?pickcode=pc1080" {
		t.Fatalf("1080p MediaSource should not have been overwritten with 4K URL: %+v", parsed.MediaSources[0])
	}
	if parsed.MediaSources[1].Path != "https://cdn.example/4k.mkv" {
		t.Fatalf("4K MediaSource should have been rewritten to 4K URL: %+v", parsed.MediaSources[1])
	}
}
