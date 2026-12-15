package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/ptadapter"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestPTPluginCustomScriptDriver(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"id":"77","title":"Andor.S02E01.2160p","size":5368709120,"seeders":33,"free":true}]}`))
		case "/dl/77":
			_, _ = w.Write([]byte("d8:announce15:http://tracker/4:infod6:lengthi1024e4:name9:andor.mkv12:piece lengthi16384e6:pieces20:12345678901234567890ee"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	u, _ := neturl.Parse(ts.URL)

	stateDir := t.TempDir()
	adapterDir := filepath.Join(stateDir, "custom-adapters")
	if err := os.MkdirAll(adapterDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pkg := ptadapter.AdapterPackage{
		FormatVersion: 1,
		ID:            "custom-demo",
		Name:          "Custom Demo",
		Version:       "1.0.0",
		Domains:       []string{u.Hostname()},
		Operations:    []string{"latest", "search", "download"},
		Script: `
function latest(ctx) {
  var r = http_get(absolute_url("/list"));
  var d = json_parse(r.body);
  return d.items.map(function (it) {
    return { torrent_id: it.id, title: it.title, size_bytes: it.size, seeders: it.seeders, free: it.free, free_factor: 0 };
  });
}
function search(ctx) { return latest(ctx); }
function download(ctx) {
  return { torrent_base64: torrent_get(absolute_url("/dl/" + ctx.input.torrent_id)), file_name: "andor.torrent" };
}
`,
	}
	raw, _ := json.Marshal(pkg)
	if err := os.WriteFile(filepath.Join(adapterDir, "custom-demo.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	p := &ptPlugin{}
	p.SetStateDir(stateDir)
	inst, err := p.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "inst-1",
		Name:    "Custom Demo",
		Type:    "pt",
		BaseURL: ts.URL,
		Token:   "cookie=1",
		Extra: map[string]any{
			"site_id": "custom-demo",
			"driver":  "custom_script",
		},
	})
	if err != nil {
		t.Fatalf("BuildInstance failed: %v", err)
	}
	ptInst := inst.(*ptInstance)
	defer ptInst.Close()

	searchRes, err := ptInst.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{Query: "Andor"})
	if err != nil {
		t.Fatalf("SearchSources failed: %v", err)
	}
	if len(searchRes.Items) != 1 || searchRes.Items[0].Title != "Andor.S02E01.2160p" {
		t.Fatalf("unexpected search result: %+v", searchRes.Items)
	}

	payload, err := ptInst.FetchSourcePayload(context.Background(), vfsplugin.SourcePayloadRequest{ExternalID: "77"})
	if err != nil {
		t.Fatalf("FetchSourcePayload failed: %v", err)
	}
	if payload.Kind != "torrent" || payload.InfoHash == "" || payload.FileName != "andor.torrent" {
		t.Fatalf("unexpected torrent payload: %+v", payload)
	}
}
