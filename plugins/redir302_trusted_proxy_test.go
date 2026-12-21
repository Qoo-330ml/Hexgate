package plugins

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

type capturedForwardedHeaders struct {
	path      string
	xffValues []string
	realIP    string
	forwarded string
	proto     string
	host      string
}

func captureForwardedHeaders(r *http.Request) capturedForwardedHeaders {
	return capturedForwardedHeaders{
		path:      r.URL.Path,
		xffValues: append([]string(nil), r.Header.Values("X-Forwarded-For")...),
		realIP:    r.Header.Get("X-Real-Ip"),
		forwarded: r.Header.Get("Forwarded"),
		proto:     r.Header.Get("X-Forwarded-Proto"),
		host:      r.Header.Get("X-Forwarded-Host"),
	}
}

func assertSingleClientIPHeaders(t *testing.T, got capturedForwardedHeaders, wantIP, wantProto string) {
	t.Helper()
	if len(got.xffValues) != 1 || got.xffValues[0] != wantIP {
		t.Fatalf("path %s: X-Forwarded-For = %#v, want single value [%q]", got.path, got.xffValues, wantIP)
	}
	if got.realIP != wantIP {
		t.Fatalf("path %s: X-Real-Ip = %q, want %q", got.path, got.realIP, wantIP)
	}
	if got.forwarded != "" {
		t.Fatalf("path %s: Forwarded header should be stripped, got %q", got.path, got.forwarded)
	}
	if wantProto != "" && got.proto != wantProto {
		t.Fatalf("path %s: X-Forwarded-Proto = %q, want %q", got.path, got.proto, wantProto)
	}
}

func TestProxyPathsConvergeSingleClientIPAcrossAPIAndPlaybackReports(t *testing.T) {
	capturedCh := make(chan capturedForwardedHeaders, 16)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		capturedCh <- captureForwardedHeaders(req)
		switch {
		case strings.HasSuffix(req.URL.Path, "/PlaybackInfo"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"MediaSources":[]}`))
		case strings.HasPrefix(req.URL.Path, "/emby/MediaSegments/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[],"TotalRecordCount":0}`))
		case strings.HasPrefix(req.URL.Path, "/emby/Users/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"100","Name":"Movie"}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer upstream.Close()

	dbPath := filepath.Join(t.TempDir(), "test.db")
	store, err := database.InitStore(database.Config{DBPath: dbPath}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatalf("init db: %v", err)
	}
	defer store.Close()

	segEnabled := true
	r := &Redir302{
		EmbyURL:                    upstream.URL,
		TrustedProxies:             []string{"192.168.10.6/32"},
		MediaSegmentsEnabled:       &segEnabled,
		MediaSegmentsMergeChapters: true,
		store:                      store,
		logger:                     zap.NewNop(),
	}
	next := caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error {
		t.Fatal("next handler should not be called when emby.url is configured")
		return nil
	})

	requests := []struct {
		name   string
		method string
		target string
		body   string
	}{
		{"lux playback start api", http.MethodPost, "http://media.example.com/api/v1/playback/start", `{"item_id":"100"}`},
		{"lux playback progress api", http.MethodPost, "http://media.example.com/api/v1/playback/progress", `{"position":10}`},
		{"emby sessions playing", http.MethodPost, "http://media.example.com/emby/Sessions/Playing?api_key=tok", `{"ItemId":"100"}`},
		{"emby sessions playing progress async", http.MethodPost, "http://media.example.com/emby/Sessions/Playing/Progress?api_key=tok", `{"PositionTicks":123}`},
		{"emby sessions playing stopped", http.MethodPost, "http://media.example.com/emby/Sessions/Playing/Stopped?api_key=tok", `{"ItemId":"100"}`},
		{"emby playbackinfo rewrite", http.MethodPost, "http://media.example.com/emby/Items/100/PlaybackInfo?api_key=tok", `{}`},
		{"emby media segments", http.MethodGet, "http://media.example.com/emby/MediaSegments/100?api_key=tok", ""},
		{"emby item detail chapters", http.MethodGet, "http://media.example.com/emby/Users/u1/Items/100?api_key=tok", ""},
	}

	waitCaptured := func(t *testing.T, wantPath string) capturedForwardedHeaders {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case got := <-capturedCh:
				if got.path == wantPath {
					return got
				}
			case <-deadline:
				t.Fatalf("timed out waiting for upstream request on %s", wantPath)
			}
		}
	}

	for _, tc := range requests {
		parsedTarget, err := neturl.Parse(tc.target)
		if err != nil {
			t.Fatalf("parse target %q: %v", tc.target, err)
		}
		wantPath := parsedTarget.Path

		t.Run("trusted_lucky/"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
			req.RemoteAddr = "192.168.10.6:44321"
			// 模拟客户端伪造最左侧 XFF + Lucky 追加真实公网 IP 与自身跳点 + 客户端自带 Forwarded/X-Real-Ip
			req.Header.Set("X-Forwarded-For", "1.1.1.1, 180.164.8.134, 192.168.10.6")
			req.Header.Set("X-Real-Ip", "2.2.2.2")
			req.Header.Set("Forwarded", "for=3.3.3.3")
			req.Header.Set("X-Forwarded-Proto", "https")
			req.Header.Set("Content-Type", "application/json")

			rec := httptest.NewRecorder()
			if err := r.ServeHTTP(rec, req, next); err != nil {
				t.Fatalf("ServeHTTP(%s): %v", tc.target, err)
			}

			got := waitCaptured(t, wantPath)
			assertSingleClientIPHeaders(t, got, "180.164.8.134", "https")
		})

		t.Run("untrusted_lan/"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
			req.RemoteAddr = "192.168.10.99:44321"
			req.Header.Set("X-Forwarded-For", "180.164.8.134")
			req.Header.Set("X-Real-Ip", "180.164.8.134")
			req.Header.Set("Forwarded", "for=180.164.8.134")
			req.Header.Set("X-Forwarded-Proto", "https")
			req.Header.Set("Content-Type", "application/json")

			rec := httptest.NewRecorder()
			if err := r.ServeHTTP(rec, req, next); err != nil {
				t.Fatalf("ServeHTTP(%s): %v", tc.target, err)
			}

			got := waitCaptured(t, wantPath)
			// 未命中 trusted_proxies：忽略伪造的 XFF/X-Real-Ip/X-Forwarded-Proto，直接使用 remote_ip 与实际协议 http
			assertSingleClientIPHeaders(t, got, "192.168.10.99", "http")
		})
	}
}

func TestProxyEmbyWebSocketConvergesSingleClientIP(t *testing.T) {
	capturedCh := make(chan capturedForwardedHeaders, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		capturedCh <- captureForwardedHeaders(req)
		if !strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "missing websocket upgrade", http.StatusBadRequest)
			return
		}
		origin, err := neturl.Parse(req.Header.Get("Origin"))
		if err != nil || !strings.EqualFold(origin.Host, req.Host) {
			http.Error(w, "origin-mismatch", http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("upstream response writer does not support hijacking")
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack upstream connection: %v", err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: test\r\n\r\n")
		_ = rw.Flush()
		line, err := rw.ReadString('\n')
		if err != nil {
			t.Errorf("read upgraded payload: %v", err)
			return
		}
		_, _ = rw.WriteString("ok:" + line)
		_ = rw.Flush()
	}))
	defer upstream.Close()

	// 在本地测试中 TCP 直连来源为 127.0.0.1，将其显式设为可信代理以模拟 Lucky 前置反代。
	r := &Redir302{
		EmbyURL:        upstream.URL,
		TrustedProxies: []string{"127.0.0.1/32"},
		logger:         zap.NewNop(),
	}
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		next := caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error {
			t.Fatal("next should not be called")
			return nil
		})
		if err := r.ServeHTTP(w, req, next); err != nil {
			t.Errorf("ServeHTTP ws: %v", err)
		}
	}))
	defer proxyServer.Close()

	for _, wsPath := range []string{"/api/v1/ws", "/embywebsocket"} {
		t.Run(wsPath, func(t *testing.T) {
			conn, err := net.Dial("tcp", strings.TrimPrefix(proxyServer.URL, "http://"))
			if err != nil {
				t.Fatalf("dial proxy: %v", err)
			}
			defer conn.Close()
			_, _ = fmt.Fprintf(conn,
				"GET %s HTTP/1.1\r\n"+
					"Host: media.example.com\r\n"+
					"Origin: https://media.example.com\r\n"+
					"X-Forwarded-For: 1.1.1.1, 180.164.8.134, 127.0.0.1\r\n"+
					"X-Real-Ip: 2.2.2.2\r\n"+
					"Forwarded: for=3.3.3.3\r\n"+
					"X-Forwarded-Proto: https\r\n"+
					"Connection: Upgrade\r\n"+
					"Upgrade: websocket\r\n"+
					"Sec-WebSocket-Version: 13\r\n"+
					"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n",
				wsPath,
			)
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			br := bufio.NewReader(conn)
			statusLine, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read ws status: %v", err)
			}
			if !strings.Contains(statusLine, "101 Switching Protocols") {
				t.Fatalf("status = %q, want 101 Switching Protocols", statusLine)
			}
			for {
				hdrLine, err := br.ReadString('\n')
				if err != nil {
					t.Fatalf("read ws headers: %v", err)
				}
				if hdrLine == "\r\n" {
					break
				}
			}
			if _, err := conn.Write([]byte("hello\n")); err != nil {
				t.Fatalf("write ws frame: %v", err)
			}
			reply, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("read ws echo: %v", err)
			}
			if reply != "ok:hello\n" {
				t.Fatalf("ws reply = %q, want %q", reply, "ok:hello\n")
			}

			select {
			case got := <-capturedCh:
				assertSingleClientIPHeaders(t, got, "180.164.8.134", "https")
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for captured ws headers on %s", wsPath)
			}
		})
	}
}

func TestRedir302HotReloadsTrustedProxiesFromConfigFile(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
system:
  trusted_proxies: []
emby:
  url: http://emby.local:8096
`), 0o644); err != nil {
		t.Fatal(err)
	}

	r := &Redir302{
		ConfigFile: cfgPath,
		logger:     zap.NewNop(),
	}
	if _, err := r.loadConfigFromFile(true); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://media.example.com/api/v1/playback/status", nil)
	req.RemoteAddr = "192.168.10.6:5555"
	req.Header.Set("X-Forwarded-For", "180.164.8.134, 192.168.10.6")

	if got := r.requestClientIP(req); got != "192.168.10.6" {
		t.Fatalf("before enabling trusted_proxies, clientIP = %q, want 192.168.10.6", got)
	}

	if err := os.WriteFile(cfgPath, []byte(`
system:
  trusted_proxies:
    - "192.168.10.6/32"
emby:
  url: http://emby.local:8096
`), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(cfgPath, future, future); err != nil {
		t.Fatal(err)
	}

	if _, err := r.loadConfigFromFile(false); err != nil {
		t.Fatal(err)
	}
	if got := r.requestClientIP(req); got != "180.164.8.134" {
		t.Fatalf("after hot-reloading trusted_proxies, clientIP = %q, want 180.164.8.134", got)
	}
}

func TestRedir302UnmarshalCaddyfileTrustedProxies(t *testing.T) {
	d := caddyfile.NewTestDispenser(`
redir302 {
	trusted_proxies 192.168.10.6/32 private_ranges
}
`)
	r := &Redir302{}
	if err := r.UnmarshalCaddyfile(d); err != nil {
		t.Fatalf("UnmarshalCaddyfile: %v", err)
	}
	if !r.LockTrustedProxies {
		t.Fatal("expected LockTrustedProxies to be true when set in Caddyfile")
	}
	r.compileTrustedProxies()

	req := httptest.NewRequest(http.MethodGet, "http://media.example.com/emby/System/Info", nil)
	req.RemoteAddr = "192.168.10.6:12345"
	req.Header.Set("X-Forwarded-For", "180.164.8.134, 192.168.10.6")
	if got := r.requestClientIP(req); got != "180.164.8.134" {
		t.Fatalf("requestClientIP = %q, want 180.164.8.134", got)
	}
}

func TestProxyEmbyClientCanceledDoesNotReturn502OrError(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		upstream.Close()
	}()

	r := &Redir302{
		EmbyURL: upstream.URL,
		logger:  zap.NewNop(),
	}

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "http://media.example.com/emby/Items/1/Images/Primary", nil).WithContext(ctx)
	rec := httptest.NewRecorder()

	errCh := make(chan error, 1)
	go func() {
		errCh <- r.proxyEmby(rec, req)
	}()

	<-started
	cancel()

	if err := <-errCh; err != nil {
		t.Fatalf("expected nil error on client-canceled request, got %v", err)
	}
	if rec.Code == http.StatusBadGateway {
		t.Fatalf("expected canceled request not to return 502 Bad Gateway, got %d", rec.Code)
	}
}
