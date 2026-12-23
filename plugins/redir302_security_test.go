package plugins

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	neturl "net/url"
	"strings"
	"sync/atomic"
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

func TestEmby48TokenAuthAvoidsUsersMe500AndHandlesRealUserTokens(t *testing.T) {
	const (
		userA      = "0c37cb10f13648b7aad9ec7c0a586f62"
		userB      = "1d48dc21024759c8bbe0fd8d1b697073"
		tokenA     = "emby-48-user-a-token"
		tokenB     = "emby-48-user-b-token"
		tokenNoSes = "emby-48-restricted-sessions-token"
	)

	var usersMeHits atomic.Int32
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		tok := req.Header.Get("X-Emby-Token")
		switch req.URL.Path {
		case "/emby/Users/Me":
			usersMeHits.Add(1)
			// Real Emby 4.8.11 behavior: "Me" fails GUID parsing with 500 FormatException.
			http.Error(w, "System.FormatException: Unrecognized Guid format.", http.StatusInternalServerError)
			return
		case "/emby/Users/" + userA:
			switch tok {
			case tokenA:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"Id":"` + userA + `","Name":"alice"}`))
			case tokenB, tokenNoSes:
				http.Error(w, "forbidden", http.StatusForbidden)
			default:
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			}
			return
		case "/emby/Users/" + userB:
			switch tok {
			case tokenB:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"Id":"` + userB + `","Name":"bob"}`))
			case tokenA, tokenNoSes:
				http.Error(w, "forbidden", http.StatusForbidden)
			default:
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			}
			return
		case "/emby/Sessions":
			switch tok {
			case tokenA:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[{"Id":"s1","UserId":"` + userA + `","DeviceId":"dev-a-1"}]`))
			case tokenB:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[
					{"Id":"s1","UserId":"` + userA + `","DeviceId":"dev-a-1"},
					{"Id":"s2","UserId":"` + userB + `","DeviceId":"dev-b-1"}
				]`))
			case tokenNoSes:
				http.Error(w, "forbidden", http.StatusForbidden)
			default:
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			}
			return
		case "/emby/System/Endpoint":
			if tok == tokenA || tok == tokenB || tok == tokenNoSes {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"IsLocal":false,"IsInNetwork":true}`))
				return
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		case "/emby/Users/admin-uid/Items/99":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"MediaSources":[{"Id":"ms-99","Path":"http://hexgate.local:2083/strm/api/302?path=media%2Fxinliaozhai.mkv"}]}`))
			return
		case "/emby/videos/99/stream.mkv":
			http.Error(w, "emby proxied fallback", http.StatusUnauthorized)
			return
		default:
			http.NotFound(w, req)
		}
	}))
	defer embySrv.Close()

	newRedir := func() *Redir302 {
		r := &Redir302{
			CacheTTL:         1800,
			EmbyURL:          embySrv.URL,
			EmbyAPIKey:       "admin-static-key",
			EmbyUserID:       "admin-uid",
			StandardSTRMHost: "hexgate.local:2083",
			logger:           zap.NewNop(),
		}
		r.embyPathCache.Store("emby:99", "media/xinliaozhai.mkv")
		for _, uid := range []string{"", userA, userB} {
			cacheKey := pathDownloadCacheKey("media/xinliaozhai.mkv", "192.0.2.1", opaqueUserKey(uid), "Infuse/8", false)
			r.downloadCache.Store(cacheKey, &downloadURLCacheEntry{
				url:       "https://cdnfhnfile.115.com/xinliaozhai.mkv?t=9999999999",
				expiresAt: time.Now().Add(time.Minute),
				fileName:  "xinliaozhai.mkv",
			})
		}
		return r
	}

	t.Run("user token without UserId succeeds via Sessions", func(t *testing.T) {
		r := newRedir()
		req := httptest.NewRequest(http.MethodGet, "http://hexgate.local/emby/videos/99/stream.mkv?Static=true&api_key="+tokenA, nil)
		req.Header.Set("User-Agent", "Infuse/8")
		rec := httptest.NewRecorder()
		if err := r.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error { return nil })); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusFound {
			t.Fatalf("expected 302, got %d (body=%q)", rec.Code, rec.Body.String())
		}
	})

	t.Run("non-admin token with 403 Sessions succeeds via System/Endpoint", func(t *testing.T) {
		r := newRedir()
		req := httptest.NewRequest(http.MethodGet, "http://hexgate.local/emby/videos/99/stream.mkv?Static=true&api_key="+tokenNoSes, nil)
		req.Header.Set("User-Agent", "Infuse/8")
		rec := httptest.NewRecorder()
		if err := r.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error { return nil })); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusFound {
			t.Fatalf("expected 302 via /emby/System/Endpoint fallback, got %d", rec.Code)
		}
	})

	t.Run("user token with DeviceId resolves exact user from multi-session response", func(t *testing.T) {
		r := newRedir()
		req := httptest.NewRequest(http.MethodGet, "http://hexgate.local/emby/videos/99/stream.mkv?DeviceId=dev-b-1&api_key="+tokenB, nil)
		ok, uid := r.verifyEmbyRequestAuth(req.Context(), req)
		if !ok || uid != userB {
			t.Fatalf("got (ok=%v, uid=%q), want (true, %q)", ok, uid, userB)
		}
	})

	t.Run("spoofed UserId is rejected and replaced with real user from Sessions", func(t *testing.T) {
		r := newRedir()
		req := httptest.NewRequest(http.MethodGet, "http://hexgate.local/emby/videos/99/stream.mkv?UserId="+userB+"&api_key="+tokenA, nil)
		ok, uid := r.verifyEmbyRequestAuth(req.Context(), req)
		if !ok || uid != userA {
			t.Fatalf("expected spoofed UserId %q to resolve to real user %q, got (ok=%v, uid=%q)", userB, userA, ok, uid)
		}
	})

	t.Run("spoofed UserId is cleared when Sessions is 403 and System/Endpoint verifies token", func(t *testing.T) {
		r := newRedir()
		req := httptest.NewRequest(http.MethodGet, "http://hexgate.local/emby/videos/99/stream.mkv?UserId="+userA+"&api_key="+tokenNoSes, nil)
		ok, uid := r.verifyEmbyRequestAuth(req.Context(), req)
		if !ok || uid != "" {
			t.Fatalf("expected (true, \"\"), got (ok=%v, uid=%q)", ok, uid)
		}
	})

	t.Run("item cache hint verifies user via Users/{id} and survives cache TTL renewal", func(t *testing.T) {
		r := newRedir()
		req := httptest.NewRequest(http.MethodGet, "http://hexgate.local/emby/videos/99/stream.mkv?api_key="+tokenA, nil)
		ok, uid := r.verifyEmbyRequestAuthWithHint(req.Context(), req, userA)
		if !ok || uid != userA {
			t.Fatalf("got (ok=%v, uid=%q), want (true, %q)", ok, uid, userA)
		}
		// Force cache entry expiration and verify next request without hint still retains verified userID.
		cacheKey := tokenCacheKey(embySrv.URL, tokenA)
		r.embyTokenAuthCache.Store(cacheKey, &embyTokenAuthCacheEntry{
			valid:     true,
			userID:    userA,
			expiresAt: time.Now().Add(-time.Second),
		})
		ok2, uid2 := r.verifyEmbyRequestAuth(req.Context(), req)
		if !ok2 || uid2 != userA {
			t.Fatalf("after TTL renewal got (ok=%v, uid=%q), want (true, %q)", ok2, uid2, userA)
		}
	})

	t.Run("invalid token is still blocked with 401 fallback", func(t *testing.T) {
		r := newRedir()
		req := httptest.NewRequest(http.MethodGet, "http://hexgate.local/emby/videos/99/stream.mkv?api_key=bogus-token", nil)
		req.Header.Set("User-Agent", "Infuse/8")
		rec := httptest.NewRecorder()
		if err := r.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error { return nil })); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for bogus token, got %d (loc=%q)", rec.Code, rec.Header().Get("Location"))
		}
	})

	if hits := usersMeHits.Load(); hits != 0 {
		t.Fatalf("expected 0 calls to /emby/Users/Me on Emby 4.8.11, got %d", hits)
	}
}

func TestParseProcNetRouteDefaultGateways(t *testing.T) {
	encodeIPv4 := func(a, b, c, d byte) string {
		v := binary.NativeEndian.Uint32([]byte{a, b, c, d})
		return fmt.Sprintf("%08X", v)
	}
	raw := strings.Join([]string{
		"Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT",
		"eth0\t00000000\t" + encodeIPv4(172, 17, 0, 1) + "\t0003\t0\t0\t0\t00000000\t0\t0\t0",
		"eth1\t00000000\t" + encodeIPv4(192, 168, 112, 1) + "\t0003\t0\t0\t100\t00000000\t0\t0\t0",
		"eth0\t000011AC\t00000000\t0001\t0\t0\t0\t0000FFFF\t0\t0\t0",
		"eth2\t00000000\t" + encodeIPv4(10, 0, 0, 1) + "\t0001\t0\t0\t0\t00000000\t0\t0\t0",
	}, "\n")

	gws := parseProcNetRouteDefaultGateways(raw)
	if len(gws) != 2 {
		t.Fatalf("got %d gateways (%v), want 2", len(gws), gws)
	}
	if gws[0] != netip.MustParseAddr("172.17.0.1") || gws[1] != netip.MustParseAddr("192.168.112.1") {
		t.Fatalf("unexpected gateways: %v", gws)
	}
}

func TestDirectEmbyServerContainerBridgeHairpinAuth(t *testing.T) {
	origDetect := detectLocalNetworkTopology
	t.Cleanup(func() {
		detectLocalNetworkTopology = origDetect
		resetLocalNetworkTopologyCache()
	})

	withTopology := func(topo localNetworkTopology) {
		detectLocalNetworkTopology = func() localNetworkTopology { return topo }
		resetLocalNetworkTopologyCache()
	}

	newSTRMRedir := func(embyURL string, additional []string) *Redir302 {
		r := &Redir302{
			CacheTTL:           1800,
			EmbyURL:            embyURL,
			additionalEmbyURLs: additional,
			StandardSTRMHost:   "192.168.10.50:2083",
			logger:             zap.NewNop(),
		}
		r.downloadCache.Store(pickCodeDownloadCacheKey("pc-bridge", "LuxPlayer/1.0.10 (iOS)"), &downloadURLCacheEntry{
			url:       "https://cdnfhnfile.115.com/bridge.mkv?t=9999999999",
			expiresAt: time.Now().Add(time.Minute),
			fileName:  "bridge.mkv",
		})
		return r
	}

	callSTRM := func(t *testing.T, r *Redir302, remoteAddr, xff string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://192.168.10.50:2083/strm/api/302?pickcode=pc-bridge", nil)
		req.RemoteAddr = remoteAddr
		req.Header.Set("User-Agent", "LuxPlayer/1.0.10 (iOS)")
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		rec := httptest.NewRecorder()
		if err := r.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error {
			t.Fatal("next should not be called")
			return nil
		})); err != nil {
			t.Fatal(err)
		}
		return rec.Code
	}

	t.Run("docker default bridge allows gateway hairpin but blocks LAN/proxy/XFF", func(t *testing.T) {
		withTopology(localNetworkTopology{
			inContainer:     true,
			localAddrs:      []netip.Addr{netip.MustParseAddr("172.17.0.8")},
			localPrefixes:   []netip.Prefix{netip.MustParsePrefix("172.17.0.0/16")},
			defaultGateways: []netip.Addr{netip.MustParseAddr("172.17.0.1")},
		})
		r := newSTRMRedir("http://192.168.10.50:8097", nil)

		if code := callSTRM(t, r, "172.17.0.1:45123", ""); code != http.StatusFound {
			t.Fatalf("expected 302 for Docker bridge gateway hairpin, got %d", code)
		}
		if code := callSTRM(t, r, "172.17.0.1:45123", "39.144.124.75"); code != http.StatusForbidden {
			t.Fatalf("expected 403 when X-Forwarded-For is present, got %d", code)
		}
		if code := callSTRM(t, r, "192.168.10.100:54348", ""); code != http.StatusForbidden {
			t.Fatalf("expected 403 for LAN browser IP, got %d", code)
		}
		if code := callSTRM(t, r, "192.168.10.6:21880", ""); code != http.StatusForbidden {
			t.Fatalf("expected 403 for reverse proxy IP, got %d", code)
		}
		if code := callSTRM(t, r, "203.0.113.9:1234", ""); code != http.StatusForbidden {
			t.Fatalf("expected 403 for public IP, got %d", code)
		}
	})

	t.Run("docker compose custom bridge allows compose gateway hairpin", func(t *testing.T) {
		withTopology(localNetworkTopology{
			inContainer:     true,
			localAddrs:      []netip.Addr{netip.MustParseAddr("192.168.112.2")},
			localPrefixes:   []netip.Prefix{netip.MustParsePrefix("192.168.112.0/20")},
			defaultGateways: []netip.Addr{netip.MustParseAddr("192.168.112.1")},
		})
		r := newSTRMRedir("http://192.168.10.50:8097", nil)

		if code := callSTRM(t, r, "192.168.112.1:38210", ""); code != http.StatusFound {
			t.Fatalf("expected 302 for compose bridge gateway hairpin, got %d", code)
		}
		if code := callSTRM(t, r, "192.168.10.100:54348", ""); code != http.StatusForbidden {
			t.Fatalf("expected 403 for LAN browser IP, got %d", code)
		}
	})

	t.Run("host network mode never trusts LAN router gateway but allows local docker bridge container", func(t *testing.T) {
		withTopology(localNetworkTopology{
			inContainer:      true,
			localAddrs:       []netip.Addr{netip.MustParseAddr("192.168.10.50"), netip.MustParseAddr("172.31.0.1")},
			localPrefixes:    []netip.Prefix{netip.MustParsePrefix("192.168.10.0/24"), netip.MustParsePrefix("172.31.0.0/16")},
			containerBridges: []netip.Prefix{netip.MustParsePrefix("172.31.0.0/16")},
			defaultGateways:  []netip.Addr{netip.MustParseAddr("192.168.10.1")},
		})
		r := newSTRMRedir("http://192.168.10.50:8097", nil)

		if code := callSTRM(t, r, "192.168.10.1:41234", ""); code != http.StatusForbidden {
			t.Fatalf("host mode must reject LAN router gateway 192.168.10.1, got %d", code)
		}
		if code := callSTRM(t, r, "192.168.10.100:54348", ""); code != http.StatusForbidden {
			t.Fatalf("host mode must reject LAN browser 192.168.10.100, got %d", code)
		}
		if code := callSTRM(t, r, "172.31.0.3:50123", ""); code != http.StatusFound {
			t.Fatalf("host mode should allow same-host lux container on local bridge 172.31.0.3, got %d", code)
		}
	})

	t.Run("macvlan never trusts LAN router gateway", func(t *testing.T) {
		withTopology(localNetworkTopology{
			inContainer:     true,
			localAddrs:      []netip.Addr{netip.MustParseAddr("192.168.10.55")},
			localPrefixes:   []netip.Prefix{netip.MustParsePrefix("192.168.10.0/24")},
			defaultGateways: []netip.Addr{netip.MustParseAddr("192.168.10.1")},
		})
		r := newSTRMRedir("http://192.168.10.50:8097", nil)

		if code := callSTRM(t, r, "192.168.10.1:41234", ""); code != http.StatusForbidden {
			t.Fatalf("macvlan must reject LAN router gateway 192.168.10.1, got %d", code)
		}
		if code := callSTRM(t, r, "192.168.10.50:41234", ""); code != http.StatusFound {
			t.Fatalf("macvlan should allow exact Emby IP 192.168.10.50, got %d", code)
		}
	})

	t.Run("public Emby URL does not enable container gateway hairpin", func(t *testing.T) {
		withTopology(localNetworkTopology{
			inContainer:     true,
			localAddrs:      []netip.Addr{netip.MustParseAddr("172.17.0.8")},
			localPrefixes:   []netip.Prefix{netip.MustParsePrefix("172.17.0.0/16")},
			defaultGateways: []netip.Addr{netip.MustParseAddr("172.17.0.1")},
		})
		r := newSTRMRedir("https://203.0.113.50:8920", nil)

		if code := callSTRM(t, r, "172.17.0.1:45123", ""); code != http.StatusForbidden {
			t.Fatalf("expected 403 when Emby URL is public, got %d", code)
		}
	})

	t.Run("additional Emby servers are also trusted for direct STRM requests", func(t *testing.T) {
		withTopology(localNetworkTopology{})
		r := newSTRMRedir("http://192.168.10.50:8097", []string{"http://192.168.10.60:8096"})

		if code := callSTRM(t, r, "192.168.10.60:45123", ""); code != http.StatusFound {
			t.Fatalf("expected 302 for additional Emby server IP, got %d", code)
		}
	})
}

func TestProxyEmbyRewritesUpstreamSTRMRedirectForLuxPlaybackTicket(t *testing.T) {
	luxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/emby/Users/pdz", "/emby/Sessions", "/emby/System/Endpoint", "/emby/Users/Me":
			// Lux rejects luxpb_ playback tickets on general Emby endpoints.
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		case "/Videos/217311/stream.mkv":
			if req.URL.Query().Get("api_key") == "luxpb_valid_ticket" {
				target := "http://192.168.10.50:2083/strm/api/302?pickcode=" + req.URL.Query().Get("MediaSourceId") + "&path=video%2Fshow%2Ftest.mkv"
				http.Redirect(w, req, target, http.StatusFound)
				return
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		default:
			http.NotFound(w, req)
		}
	}))
	defer luxSrv.Close()

	r := &Redir302{
		CacheTTL:         1800,
		EmbyURL:          luxSrv.URL,
		StandardSTRMHost: "192.168.10.50:2083",
		TrustedProxies:   []string{"192.168.10.6/32"},
		logger:           zap.NewNop(),
	}
	r.downloadCache.Store(pickCodeDownloadCacheKey("pc-direct", "LuxPlayer/1.0.10 (iOS)")+"|uk="+opaqueUserKey("pdz"), &downloadURLCacheEntry{
		url:       "https://cdnfhnfile.115.com/direct.mkv?t=9999999999",
		expiresAt: time.Now().Add(time.Minute),
		fileName:  "direct.mkv",
	})

	t.Run("direct CDN resolution rewrites upstream STRM 302 in one hop", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "http://lux.pdzhou.top/Videos/217311/stream.mkv?MediaSourceId=pc-direct&UserId=pdz&api_key=luxpb_valid_ticket&luxPlaybackTicketVersion=2", nil)
		req.RemoteAddr = "192.168.10.6:21880"
		req.Header.Set("X-Forwarded-For", "39.144.124.75")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("User-Agent", "LuxPlayer/1.0.10 (iOS)")
		rec := httptest.NewRecorder()
		if err := r.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error { return nil })); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusFound {
			t.Fatalf("expected 302, got %d", rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "https://cdnfhnfile.115.com/direct.mkv?t=9999999999" {
			t.Fatalf("expected direct CDN redirect, got %q", loc)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("expected Cache-Control: no-store, got %q", cc)
		}
	})

	t.Run("fallback signs public URL and accepts double-encoded path on public domain", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "http://lux.pdzhou.top/Videos/217311/stream.mkv?MediaSourceId=pc-uncached&UserId=pdz&api_key=luxpb_valid_ticket&luxPlaybackTicketVersion=2", nil)
		req.RemoteAddr = "192.168.10.6:21880"
		req.Header.Set("X-Forwarded-For", "39.144.124.75")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("User-Agent", "LuxPlayer/1.0.10 (iOS)")
		rec := httptest.NewRecorder()
		if err := r.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error { return nil })); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusFound {
			t.Fatalf("expected 302 fallback, got %d", rec.Code)
		}
		loc := rec.Header().Get("Location")
		if !strings.HasPrefix(loc, "https://lux.pdzhou.top/strm/api/302?") {
			t.Fatalf("expected signed public STRM URL on lux.pdzhou.top, got %q", loc)
		}
		parsed, err := neturl.Parse(loc)
		if err != nil {
			t.Fatalf("parse signed Location: %v", err)
		}
		if parsed.Query().Get("sig") == "" || parsed.Query().Get("exp") == "" {
			t.Fatalf("expected sig & exp in fallback STRM URL, got %q", loc)
		}

		// Populate cache and simulate LuxPlayer double-encoding %2F -> %252F while following Location.
		r.downloadCache.Store(pickCodeDownloadCacheKey("pc-uncached", "LuxPlayer/1.0.10 (iOS)")+"|uk="+opaqueUserKey("pdz"), &downloadURLCacheEntry{
			url:       "https://cdnfhnfile.115.com/fallback.mkv?t=9999999999",
			expiresAt: time.Now().Add(time.Minute),
			fileName:  "fallback.mkv",
		})
		doubleEncodedLoc := strings.Replace(loc, "video%2Fshow%2Ftest.mkv", "video%252Fshow%252Ftest.mkv", 1)
		followReq := httptest.NewRequest(http.MethodGet, doubleEncodedLoc, nil)
		followReq.RemoteAddr = "192.168.10.6:21881"
		followReq.Header.Set("X-Forwarded-For", "39.144.124.75")
		followReq.Header.Set("X-Forwarded-Proto", "https")
		followReq.Header.Set("User-Agent", "LuxPlayer/1.0.10 (iOS)")
		followRec := httptest.NewRecorder()
		if err := r.ServeHTTP(followRec, followReq, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error {
			t.Fatal("next should not be called for signed public STRM URL")
			return nil
		})); err != nil {
			t.Fatal(err)
		}
		if followRec.Code != http.StatusFound {
			t.Fatalf("expected 302 when following signed double-encoded STRM URL, got %d (body=%q)", followRec.Code, followRec.Body.String())
		}
		if got := followRec.Header().Get("Location"); got != "https://cdnfhnfile.115.com/fallback.mkv?t=9999999999" {
			t.Fatalf("expected CDN redirect after signed follow, got %q", got)
		}
	})

	t.Run("unauthenticated Lux request still returns 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "http://lux.pdzhou.top/Videos/217311/stream.mkv?MediaSourceId=pc-direct&api_key=bad_ticket", nil)
		req.RemoteAddr = "192.168.10.6:21880"
		req.Header.Set("User-Agent", "LuxPlayer/1.0.10 (iOS)")
		rec := httptest.NewRecorder()
		if err := r.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error { return nil })); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for invalid Lux ticket, got %d", rec.Code)
		}
	})
}
