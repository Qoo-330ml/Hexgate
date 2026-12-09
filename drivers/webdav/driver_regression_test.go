package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestWebDAVNoDoublePercentDecodeAndNoDeleteMethodDowngrade(t *testing.T) {
	deleteMethodSeen := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PROPFIND":
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusMultiStatus)
			// Literal filename "100%25 ok.mkv" is single-encoded in href as "100%2525%20ok.mkv".
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/dav/</D:href>
    <D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
  <D:response>
    <D:href>/dav/100%2525%20ok.mkv</D:href>
    <D:propstat><D:prop><D:getcontentlength>42</D:getcontentlength><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>
  </D:response>
</D:multistatus>`)
		case http.MethodDelete:
			deleteMethodSeen = r.Method
			w.Header().Set("Location", r.URL.Path+"/")
			w.WriteHeader(http.StatusMovedPermanently)
		case http.MethodGet:
			deleteMethodSeen = http.MethodGet
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	drv, err := NewDriver(Config{
		Name:    "dav",
		BaseURL: srv.URL + "/dav?ignored=1",
	})
	if err != nil {
		t.Fatalf("NewDriver error: %v", err)
	}
	defer drv.Close()

	entries, err := drv.List(context.Background(), "/")
	if err != nil {
		t.Fatalf("List error: %v", err)
	}
	if len(entries) != 1 || entries[0].Path != "/100%25 ok.mkv" {
		t.Fatalf("expected single percent-decoded path '/100%%25 ok.mkv', got %+v", entries)
	}

	// DELETE receiving 301 must NOT be silently downgraded to GET (which would return 200 OK).
	err = drv.Delete(context.Background(), "/dir")
	if err == nil {
		t.Fatalf("expected error on 301 redirect for DELETE, got nil")
	}
	if deleteMethodSeen == http.MethodGet {
		t.Fatalf("DELETE redirect was downgraded to GET")
	}
	var pe *vfsplugin.PluginError
	if pe == nil {
		_ = pe
	}
}
