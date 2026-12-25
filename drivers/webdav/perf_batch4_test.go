package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWebDAVExportTreeConcurrentAndRoundTripSavings(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var propfindCalls atomic.Int32
	var mkcolCalls atomic.Int32
	var lastDeletePath atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			propfindCalls.Add(1)
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
			inFlight.Add(-1)

			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			if r.URL.Path == "/dav/" {
				var b strings.Builder
				b.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
				b.WriteString(`<D:response><D:href>/dav/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
				for i := 1; i <= 6; i++ {
					fmt.Fprintf(&b, `<D:response><D:href>/dav/dir%d/</D:href><D:propstat><D:prop><D:displayname>dir%d</D:displayname><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, i, i)
				}
				b.WriteString(`</D:multistatus>`)
				_, _ = io.WriteString(w, b.String())
				return
			}
			dirTrim := strings.TrimSuffix(r.URL.Path, "/")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">
<D:response><D:href>%s/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
<D:response><D:href>%s/video.mkv</D:href><D:propstat><D:prop><D:getcontentlength>4096</D:getcontentlength><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>
</D:multistatus>`, dirTrim, dirTrim)
		case "MKCOL":
			mkcolCalls.Add(1)
			w.WriteHeader(http.StatusCreated)
		case http.MethodDelete:
			lastDeletePath.Store(r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	drv, err := NewDriver(Config{Name: "dav-perf", BaseURL: srv.URL + "/dav"})
	if err != nil {
		t.Fatalf("NewDriver error: %v", err)
	}
	defer drv.Close()

	ctx := context.Background()
	tree, err := drv.ExportTreeEntries(ctx, "/", "/", 5*time.Second)
	if err != nil {
		t.Fatalf("ExportTreeEntries error: %v", err)
	}
	if len(tree) != 12 {
		t.Fatalf("expected 12 entries, got %d", len(tree))
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent PROPFIND (maxInFlight >= 2), got %d", maxInFlight.Load())
	}
	for i := 0; i < 6; i++ {
		wantDir := fmt.Sprintf("/dir%d", i+1)
		if tree[i].Path != wantDir {
			t.Fatalf("tree[%d].Path = %q, want %q", i, tree[i].Path, wantDir)
		}
		wantFile := fmt.Sprintf("/dir%d/video.mkv", i+1)
		if tree[6+i].Path != wantFile {
			t.Fatalf("tree[%d].Path = %q, want %q", 6+i, tree[6+i].Path, wantFile)
		}
	}

	beforeCalls := propfindCalls.Load()
	// StatByPath should be served from EntryCache without any PROPFIND.
	st, err := drv.StatByPath(ctx, "/dir1/video.mkv")
	if err != nil || st.Size != 4096 {
		t.Fatalf("StatByPath unexpected result: %+v err=%v", st, err)
	}
	// MakeDir for a new folder should send only MKCOL (0 PROPFINDs).
	mkEntry, err := drv.MakeDir(ctx, "/", "NewDir")
	if err != nil || !mkEntry.IsDir || mkEntry.Path != "/NewDir" {
		t.Fatalf("MakeDir unexpected result: %+v err=%v", mkEntry, err)
	}
	if mkcolCalls.Load() != 1 {
		t.Fatalf("expected 1 MKCOL call, got %d", mkcolCalls.Load())
	}
	// Delete of cached directory should know isDir=true without extra PROPFIND.
	if err := drv.Delete(ctx, "/dir1"); err != nil {
		t.Fatalf("Delete error: %v", err)
	}
	if got, _ := lastDeletePath.Load().(string); got != "/dav/dir1/" {
		t.Fatalf("expected trailing-slash DELETE /dav/dir1/, got %q", got)
	}
	if propfindCalls.Load() != beforeCalls {
		t.Fatalf("expected 0 extra PROPFIND calls for cached StatByPath/MakeDir/Delete, got +%d", propfindCalls.Load()-beforeCalls)
	}
}
