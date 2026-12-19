package ptadapter

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"strings"
	"testing"
)

func hostFromBenchServer(tb testing.TB, ts *httptest.Server) string {
	tb.Helper()
	u, err := neturl.Parse(ts.URL)
	if err != nil {
		tb.Fatalf("parse server url: %v", err)
	}
	return u.Hostname()
}

func buildWave7SampleHTML(rows int) string {
	var b strings.Builder
	b.WriteString(`<!doctype html><html><body><table class="torrents">`)
	for i := 0; i < rows; i++ {
		fmt.Fprintf(&b, `<tr class="row"><td class="title"><a class="dl" href="/download.php?id=%d">Sample.Movie.%03d.2025.2160p.REMUX</a><span class="sub">中字</span></td><td class="seeders">%d</td></tr>`, i+1, i+1, 20+i)
	}
	b.WriteString(`</table></body></html>`)
	return b.String()
}

func TestSandboxProgramCacheAndLazyHTMLSelectors(t *testing.T) {
	sampleHTML := buildWave7SampleHTML(12)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(sampleHTML))
	}))
	defer srv.Close()

	pkg := &AdapterPackage{
		FormatVersion: 1,
		ID:            "wave7-bench-pt",
		Name:          "Wave7 Bench PT",
		Version:       "1.0.0",
		Domains:       []string{hostFromBenchServer(t, srv)},
		Operations:    []string{"search"},
		Script: `
function search(ctx) {
  var resp = http_get(absolute_url("/torrents.php?q=" + url_encode(ctx.input.query || "")), { auth: "cookie" });
  var rows = html_select(resp.body, "table.torrents tr.row");
  return rows.map(function (row, i) {
    var a = row.select("a.dl")[0];
    var sub = row.select("span.sub")[0];
    var seed = row.select("td.seeders")[0];
    return {
      torrent_id: "t-" + i,
      title: a.text,
      subtitle: sub.text,
      download_url: absolute_url(a.attrs.href),
      seeders: parseInt(seed.text, 10)
    };
  });
}
`,
	}
	opts := RuntimeOptions{
		BaseURL:     srv.URL,
		Credentials: AdapterCredentials{Cookie: "c_secure_uid=1"},
		HTTPClient:  srv.Client(),
	}

	// Execute twice to exercise both cold and cached compiled program + selector cache + lazy HTML nodes.
	for run := 0; run < 2; run++ {
		items, err := ExecuteItems(context.Background(), pkg, "search", ExecutionInput{Query: "Sample"}, opts)
		if err != nil {
			t.Fatalf("run %d ExecuteItems failed: %v", run, err)
		}
		if len(items) != 12 {
			t.Fatalf("run %d expected 12 items, got %d", run, len(items))
		}
		if items[0].Title != "Sample.Movie.001.2025.2160p.REMUX" || items[0].Seeders != 20 {
			t.Fatalf("run %d unexpected first item: %+v", run, items[0])
		}
	}
}

func BenchmarkSandbox_ExecuteSearch_CachedProgramAndHTML(b *testing.B) {
	sampleHTML := buildWave7SampleHTML(50)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(sampleHTML))
	}))
	defer srv.Close()

	pkg := &AdapterPackage{
		FormatVersion: 1,
		ID:            "wave7-bench-pt",
		Name:          "Wave7 Bench PT",
		Version:       "1.0.0",
		Domains:       []string{hostFromBenchServer(b, srv)},
		Operations:    []string{"search"},
		Script: `
function search(ctx) {
  var resp = http_get(absolute_url("/torrents.php"), { auth: "cookie" });
  var rows = html_select(resp.body, "table.torrents tr.row");
  return rows.map(function (row, i) {
    var a = row.select("a.dl")[0];
    var seed = row.select("td.seeders")[0];
    return {
      torrent_id: "t-" + i,
      title: a.text,
      download_url: absolute_url(a.attrs.href),
      seeders: parseInt(seed.text, 10)
    };
  });
}
`,
	}
	opts := RuntimeOptions{
		BaseURL:     srv.URL,
		Credentials: AdapterCredentials{Cookie: "c_secure_uid=1"},
		HTTPClient:  srv.Client(),
	}

	// Warm caches.
	if _, err := ExecuteItems(context.Background(), pkg, "search", ExecutionInput{Query: "Sample"}, opts); err != nil {
		b.Fatalf("warmup failed: %v", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		items, err := ExecuteItems(context.Background(), pkg, "search", ExecutionInput{Query: "Sample"}, opts)
		if err != nil || len(items) != 50 {
			b.Fatalf("ExecuteItems failed: len=%d err=%v", len(items), err)
		}
	}
}

func BenchmarkSandbox_GetCompiledProgram_Hit(b *testing.B) {
	script := `function search(ctx) { return []; }`
	if _, err := getCompiledProgram("bench-hit", script); err != nil {
		b.Fatalf("warmup: %v", err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := getCompiledProgram("bench-hit", script); err != nil {
			b.Fatalf("getCompiledProgram: %v", err)
		}
	}
}
