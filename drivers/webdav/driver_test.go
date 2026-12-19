package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestWebDAVDriverOperationsAndUDSPlugin(t *testing.T) {
	var authSeen string
	var movedDest string
	var uploaded []byte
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
		case http.MethodPut:
			uploaded, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	sock := filepath.Join("/tmp", fmt.Sprintf("hg-wd-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sock) })

	ln, udsSrv, err := vfsplugin.StartUDS(sock, webdavPlugin{})
	if err != nil {
		t.Fatalf("StartUDS error: %v", err)
	}
	go func() { _ = udsSrv.Serve(ln) }()
	defer udsSrv.Close()

	client := vfsplugin.NewClient(sock)
	ctx := context.Background()
	if err := client.UpsertInstance(ctx, vfsplugin.InstanceConfig{
		ID:       "dav-1",
		Name:     "my-dav",
		Type:     "webdav",
		Enabled:  true,
		BaseURL:  srv.URL + "/dav",
		RootPath: "/Media",
		Username: "alice",
		Password: "secret",
	}); err != nil {
		t.Fatalf("UpsertInstance error: %v", err)
	}

	entries, err := client.List(ctx, "dav-1", "0")
	if err != nil {
		t.Fatalf("List root error: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "Movies" || !entries[0].IsDir || entries[0].Path != "/Movies" {
		t.Fatalf("unexpected root entries: %+v", entries)
	}
	if !strings.HasPrefix(authSeen, "Basic ") {
		t.Fatalf("expected Basic auth header, got %q", authSeen)
	}

	tree, err := client.ExportTreeEntries(ctx, "dav-1", "0", "/", 5*time.Second)
	if err != nil {
		t.Fatalf("ExportTreeEntries error: %v", err)
	}
	if len(tree) != 2 || tree[0].Path != "/Movies" || tree[1].Path != "/Movies/Test Film.mkv" {
		t.Fatalf("unexpected tree entries: %+v", tree)
	}

	if err := client.Rename(ctx, "dav-1", "/Movies/Test Film.mkv", "Renamed.mkv"); err != nil {
		t.Fatalf("Rename error: %v", err)
	}
	if !strings.HasSuffix(movedDest, "/dav/Media/Movies/Renamed.mkv") {
		t.Fatalf("unexpected MOVE Destination header: %q", movedDest)
	}

	if err := client.UploadStream(ctx, "dav-1", "/Movies", "note.txt", 9, bytes.NewReader([]byte("webdav-io"))); err != nil {
		t.Fatalf("UploadStream error: %v", err)
	}
	if string(uploaded) != "webdav-io" {
		t.Fatalf("unexpected uploaded content: %q", string(uploaded))
	}

	res, err := client.ResolveStream(ctx, "dav-1", "/Movies/Test Film.mkv", "Infuse/7.0")
	if err != nil {
		t.Fatalf("ResolveStream error: %v", err)
	}
	if res.Mode != vfsplugin.StreamModeProxy {
		t.Fatalf("expected StreamModeProxy for authenticated WebDAV, got %s", res.Mode)
	}
	if !strings.HasPrefix(res.Header.Get("Authorization"), "Basic ") {
		t.Fatalf("expected Authorization header on stream resolution")
	}
	if res.URL != srv.URL+"/dav/Media/Movies/Test%20Film.mkv" && res.URL != srv.URL+"/dav/Media/Movies/Test Film.mkv" {
		t.Fatalf("unexpected stream URL: %q", res.URL)
	}
	if res.CacheTTLSec <= 0 {
		t.Fatalf("expected positive CacheTTLSec for WebDAV stream resolution, got %d", res.CacheTTLSec)
	}
}

func TestWebDAVMultiPropstatAndDirDelete(t *testing.T) {
	var deletedPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			if r.URL.Path == "/dav/OldDir" || r.URL.Path == "/dav/OldDir/" {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/OldDir/</D:href>
    <D:propstat><D:prop><D:displayname>OldDir</D:displayname></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
    <D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/Ghost.mkv</D:href>
    <D:propstat><D:prop><D:getcontentlength/></D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
				return
			}
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/Split.mkv</D:href>
    <D:propstat><D:prop><D:displayname>Split.mkv</D:displayname></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
    <D:propstat><D:prop><D:getcontentlength>4096</D:getcontentlength></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
    <D:propstat><D:prop><D:getetag/></D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
		case http.MethodDelete:
			deletedPaths = append(deletedPaths, r.URL.Path)
			if r.URL.Path == "/dav/OldDir/" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusConflict)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	drv, err := NewDriver(Config{
		Name:    "dav-multi",
		BaseURL: srv.URL + "/dav",
	})
	if err != nil {
		t.Fatalf("NewDriver error: %v", err)
	}
	ctx := context.Background()

	entry, err := drv.StatByPath(ctx, "/Split.mkv")
	if err != nil {
		t.Fatalf("StatByPath error: %v", err)
	}
	if entry.Size != 4096 || entry.Name != "Split.mkv" {
		t.Fatalf("expected merged propstats (size=4096, name=Split.mkv), got %+v", entry)
	}

	entries, err := drv.propfind(ctx, "/OldDir", "1")
	if err != nil {
		t.Fatalf("propfind error: %v", err)
	}
	if len(entries) != 1 || !entries[0].IsDir {
		t.Fatalf("expected 404-only Ghost.mkv skipped and OldDir dir parsed, got %+v", entries)
	}

	if err := drv.Delete(ctx, "/OldDir"); err != nil {
		t.Fatalf("Delete directory error: %v", err)
	}
	if len(deletedPaths) == 0 || deletedPaths[len(deletedPaths)-1] != "/dav/OldDir/" {
		t.Fatalf("expected trailing-slash DELETE for directory, got %+v", deletedPaths)
	}

	if err := drv.UploadStream(ctx, "/", "../bad.txt", 1, bytes.NewReader([]byte("x"))); err == nil {
		t.Fatalf("expected error for traversal upload filename")
	}
}
