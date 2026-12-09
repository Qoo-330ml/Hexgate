package vfs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWebDAVDriverOperationsAndProxyStream(t *testing.T) {
	var authSeen string
	var movedDest string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authSeen = r.Header.Get("Authorization")
		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			if r.URL.Path == "/dav/Media/Movies/Test Film.mkv" {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/Media/Movies/Test%20Film.mkv</D:href>
    <D:propstat><D:prop><D:getcontentlength>1048576</D:getcontentlength><D:getlastmodified>Wed, 09 Dec 2026 08:00:00 GMT</D:getlastmodified><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
				return
			}
			if r.URL.Path == "/dav/Media/Movies/" {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/Media/Movies/</D:href>
    <D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/Media/Movies/Test%20Film.mkv</D:href>
    <D:propstat><D:prop><D:getcontentlength>1048576</D:getcontentlength><D:getlastmodified>Wed, 09 Dec 2026 08:00:00 GMT</D:getlastmodified><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
				return
			}
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/Media/</D:href>
    <D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/Media/Movies/</D:href>
    <D:propstat><D:prop><D:displayname>Movies</D:displayname><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
		case "MKCOL":
			w.WriteHeader(http.StatusCreated)
		case "MOVE":
			movedDest = r.Header.Get("Destination")
			w.WriteHeader(http.StatusCreated)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	drv, err := NewWebDAVDriver(WebDAVConfig{
		Name:     "my-dav",
		BaseURL:  srv.URL + "/dav",
		RootPath: "/Media",
		Username: "alice",
		Password: "secret",
	})
	if err != nil {
		t.Fatalf("NewWebDAVDriver error: %v", err)
	}

	ctx := context.Background()
	entries, err := drv.List(ctx, "0")
	if err != nil {
		t.Fatalf("List root error: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "Movies" || !entries[0].IsDir || entries[0].Path != "/Movies" {
		t.Fatalf("unexpected root entries: %+v", entries)
	}
	if !strings.HasPrefix(authSeen, "Basic ") {
		t.Fatalf("expected Basic auth header, got %q", authSeen)
	}

	paths, err := drv.ExportTreePaths(ctx, "0", 5*time.Second)
	if err != nil {
		t.Fatalf("ExportTreePaths error: %v", err)
	}
	if len(paths) != 2 || paths[0] != "/Movies" || paths[1] != "/Movies/Test Film.mkv" {
		t.Fatalf("unexpected tree paths: %+v", paths)
	}

	if err := drv.Rename(ctx, "/Movies/Test Film.mkv", "Renamed.mkv"); err != nil {
		t.Fatalf("Rename error: %v", err)
	}
	if !strings.HasSuffix(movedDest, "/dav/Media/Movies/Renamed.mkv") {
		t.Fatalf("unexpected MOVE Destination header: %q", movedDest)
	}

	res, err := drv.ResolveStream(ctx, "/Movies/Test Film.mkv", "Infuse/7.0")
	if err != nil {
		t.Fatalf("ResolveStream error: %v", err)
	}
	if res.Mode != StreamModeProxy {
		t.Fatalf("expected StreamModeProxy for authenticated WebDAV, got %s", res.Mode)
	}
	if !strings.HasPrefix(res.Header.Get("Authorization"), "Basic ") {
		t.Fatalf("expected Authorization header on stream resolution")
	}
	if res.URL != srv.URL+"/dav/Media/Movies/Test%20Film.mkv" && res.URL != srv.URL+"/dav/Media/Movies/Test Film.mkv" {
		t.Fatalf("unexpected stream URL: %q", res.URL)
	}
}

func TestOpenListDriverLoginAndResolveStream(t *testing.T) {
	loginCount := 0
	var movePayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/login":
			loginCount++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{"token": "jwt-tok-1"},
			})
		case "/api/fs/list":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if r.Header.Get("Authorization") != "jwt-tok-1" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "unauthorized"})
				return
			}
			switch body["path"] {
			case "/Cloud":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 200,
					"data": map[string]any{
						"content": []map[string]any{
							{"name": "Shows", "is_dir": true},
						},
					},
				})
			case "/Cloud/Shows":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 200,
					"data": map[string]any{
						"content": []map[string]any{
							{"name": "S01E01.mkv", "size": 2048, "is_dir": false},
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 500, "message": "unexpected path"})
			}
		case "/api/fs/get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"data": map[string]any{
					"name":    "S01E01.mkv",
					"size":    2048,
					"is_dir":  false,
					"raw_url": "https://cdn.quark.example/file/123",
					"header": map[string]string{
						"User-Agent": "QuarkPlayer/1.0",
						"Referer":    "https://pan.quark.cn/",
					},
				},
			})
		case "/api/fs/move":
			_ = json.NewDecoder(r.Body).Decode(&movePayload)
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "message": "success"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 404, "message": "not found"})
		}
	}))
	defer srv.Close()

	drv, err := NewOpenListDriver(OpenListConfig{
		Name:     "quark-openlist",
		BaseURL:  srv.URL,
		RootPath: "/Cloud",
		Username: "admin",
		Password: "pwd",
	})
	if err != nil {
		t.Fatalf("NewOpenListDriver error: %v", err)
	}

	ctx := context.Background()
	tree, err := drv.ExportTreePaths(ctx, "0", 5*time.Second)
	if err != nil {
		t.Fatalf("ExportTreePaths error: %v", err)
	}
	if len(tree) != 2 || tree[0] != "/Shows" || tree[1] != "/Shows/S01E01.mkv" {
		t.Fatalf("unexpected tree: %+v", tree)
	}
	if loginCount != 1 {
		t.Fatalf("expected 1 cached login call, got %d", loginCount)
	}

	if err := drv.Move(ctx, "/Archive", "/Shows/S01E01.mkv"); err != nil {
		t.Fatalf("Move error: %v", err)
	}
	if movePayload["src_dir"] != "/Cloud/Shows" || movePayload["dst_dir"] != "/Cloud/Archive" {
		t.Fatalf("unexpected move payload: %+v", movePayload)
	}

	res, err := drv.ResolveStream(ctx, "/Shows/S01E01.mkv", "Emby/4.8")
	if err != nil {
		t.Fatalf("ResolveStream error: %v", err)
	}
	if res.URL != "https://cdn.quark.example/file/123" {
		t.Fatalf("unexpected raw_url: %q", res.URL)
	}
	// Non-UA header (Referer) triggers safe proxy mode automatically so Referer is preserved for upstream CDN.
	if res.Mode != StreamModeProxy {
		t.Fatalf("expected StreamModeProxy when custom Referer header required, got %s", res.Mode)
	}
}
