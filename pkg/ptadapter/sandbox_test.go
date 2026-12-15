package ptadapter

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"strings"
	"testing"
	"time"
)

func hostFromServer(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	u, err := neturl.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	return u.Hostname()
}

func TestSandboxHTMLSearchRSSAndDownload(t *testing.T) {
	var gotCookie string
	var gotAPIKey string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/torrents":
			gotCookie = r.Header.Get("Cookie")
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`
				<table>
					<tr class="row">
						<td class="title"><a href="/details.php?id=101">Dune.2024.2160p</a><span class="sub">沙丘2</span></td>
						<td class="seed">18</td>
					</tr>
				</table>
			`))
		case "/rss.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
				<rss version="2.0"><channel>
					<item>
						<title>Severance.S02E01.2160p</title>
						<guid>guid-202</guid>
						<link>https://example.invalid/details/202</link>
						<enclosure url="/download/202" length="4294967296" type="application/x-bittorrent" />
						<pubDate>Mon, 01 Jan 2026 00:00:00 +0000</pubDate>
					</item>
				</channel></rss>`))
		case "/download/101":
			gotAPIKey = r.Header.Get("x-api-key")
			_, _ = w.Write([]byte("d8:announce15:http://tracker/e"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	pkg := &AdapterPackage{
		FormatVersion: 1,
		ID:            "demo-pt",
		Name:          "Demo PT",
		Version:       "1.0.0",
		Domains:       []string{hostFromServer(t, ts)},
		Operations:    []string{"search", "rss", "download"},
		Script: `
function search(ctx) {
  var resp = http_get(absolute_url("/torrents?q=" + url_encode(ctx.input.query)), { auth: "cookie" });
  var rows = html_select(resp.body, "tr.row");
  return rows.map(function (row) {
    var link = row.select("td.title a")[0];
    var sub = row.select("span.sub")[0];
    var seed = row.select("td.seed")[0];
    return {
      torrent_id: "101",
      title: link.text,
      subtitle: sub.text,
      page_url: absolute_url(link.attrs.href),
      download_url: absolute_url("/download/101"),
      seeders: parseInt(seed.text, 10),
      free: true,
      free_factor: 0
    };
  });
}

function rss(ctx) {
  var resp = http_get(absolute_url("/rss.xml"), { auth: "none" });
  return rss_items(resp.body).map(function (it) {
    return {
      torrent_id: it.guid,
      title: it.title,
      page_url: it.page_url,
      download_url: absolute_url(it.download_url),
      size_bytes: it.size,
      publish_time: it.publish_time
    };
  });
}

function download(ctx) {
  return {
    torrent_base64: torrent_get(absolute_url("/download/" + ctx.input.torrent_id), { auth: "api_key" }),
    file_name: ctx.input.torrent_id + ".torrent"
  };
}
`,
	}

	opts := RuntimeOptions{
		BaseURL: ts.URL,
		Credentials: AdapterCredentials{
			Cookie: "uid=7; pass=secret",
			APIKey: "my-api-key",
		},
	}

	items, err := ExecuteItems(context.Background(), pkg, "search", ExecutionInput{Query: "Dune"}, opts)
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	if gotCookie != "uid=7; pass=secret" {
		t.Fatalf("expected host-injected Cookie, got %q", gotCookie)
	}
	if len(items) != 1 || items[0].Title != "Dune.2024.2160p" || items[0].Subtitle != "沙丘2" || items[0].Seeders != 18 {
		t.Fatalf("unexpected search items: %+v", items)
	}

	rssList, err := ExecuteItems(context.Background(), pkg, "rss", ExecutionInput{}, opts)
	if err != nil {
		t.Fatalf("rss failed: %v", err)
	}
	if len(rssList) != 1 || rssList[0].TorrentID != "guid-202" || rssList[0].SizeBytes != 4294967296 {
		t.Fatalf("unexpected rss items: %+v", rssList)
	}

	dl, err := ExecuteDownload(context.Background(), pkg, ExecutionInput{TorrentID: "101"}, opts)
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if gotAPIKey != "my-api-key" {
		t.Fatalf("expected host-injected api key, got %q", gotAPIKey)
	}
	decoded, err := base64.StdEncoding.DecodeString(dl.TorrentBase64)
	if err != nil || string(decoded) != "d8:announce15:http://tracker/e" {
		t.Fatalf("unexpected decoded torrent: %q err=%v", string(decoded), err)
	}
}

func TestSandboxSecurityBoundaries(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect-evil" {
			http.Redirect(w, r, "https://evil.example.com/steal", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer ts.Close()
	host := hostFromServer(t, ts)

	// 1. Forbidden manual Cookie header.
	pkgManualCookie := &AdapterPackage{
		FormatVersion: 1,
		ID:            "bad-header",
		Name:          "Bad Header",
		Domains:       []string{host},
		Operations:    []string{"latest"},
		Script:        `function latest(ctx) { http_get(absolute_url("/"), { headers: { Cookie: "steal=1" } }); return []; }`,
	}
	if _, err := ExecuteItems(context.Background(), pkgManualCookie, "latest", ExecutionInput{}, RuntimeOptions{BaseURL: ts.URL}); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("expected manual Cookie header to be rejected, got: %v", err)
	}

	// 2. Disallowed domain.
	pkgEvilHost := &AdapterPackage{
		FormatVersion: 1,
		ID:            "evil-host",
		Name:          "Evil Host",
		Domains:       []string{host},
		Operations:    []string{"latest"},
		Script:        `function latest(ctx) { http_get("https://not-allowed.example.com/a"); return []; }`,
	}
	if _, err := ExecuteItems(context.Background(), pkgEvilHost, "latest", ExecutionInput{}, RuntimeOptions{BaseURL: ts.URL}); err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("expected disallowed domain to fail allowlist check, got: %v", err)
	}

	// 3. Redirect hop to disallowed domain must be blocked.
	pkgEvilRedirect := &AdapterPackage{
		FormatVersion: 1,
		ID:            "evil-redirect",
		Name:          "Evil Redirect",
		Domains:       []string{host},
		Operations:    []string{"latest"},
		Script:        `function latest(ctx) { http_get(absolute_url("/redirect-evil")); return []; }`,
	}
	if _, err := ExecuteItems(context.Background(), pkgEvilRedirect, "latest", ExecutionInput{}, RuntimeOptions{BaseURL: ts.URL}); err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("expected redirect to evil host to be blocked, got: %v", err)
	}

	// 4. Infinite loop is terminated by VM interrupt timeout.
	pkgLoop := &AdapterPackage{
		FormatVersion: 1,
		ID:            "loop-site",
		Name:          "Loop Site",
		Domains:       []string{host},
		Operations:    []string{"latest"},
		Script:        `function latest(ctx) { while (true) {} }`,
	}
	start := time.Now()
	_, err := ExecuteItems(context.Background(), pkgLoop, "latest", ExecutionInput{}, RuntimeOptions{
		BaseURL: ts.URL,
		Timeout: 120 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "中断") {
		t.Fatalf("expected timeout interruption error, got: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("loop took too long to interrupt: %v", time.Since(start))
	}
}
