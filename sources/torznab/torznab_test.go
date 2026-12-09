package main

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestTorznabSearchFeedAndPayloadValidation(t *testing.T) {
	validInfo := "d6:lengthi1048576e4:name9:movie.mkv12:piece lengthi262144e6:pieces20:12345678901234567890e"
	validTorrent := []byte("d8:announce19:http://tracker/test4:info" + validInfo + "e")

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api":
			if r.URL.Query().Get("apikey") != "secret-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed">
  <channel>
    <title>Mock Prowlarr</title>
    <item>
      <title>Dune.Part.Two.2024.2160p.WEB-DL.H265.DV-TEST</title>
      <guid>https://site.local/details.php?id=991</guid>
      <comments>https://site.local/details.php?id=991</comments>
      <pubDate>Tue, 08 Dec 2026 10:00:00 +0800</pubDate>
      <size>15000000000</size>
      <enclosure url="` + srv.URL + `/dl/991.torrent" length="15000000000" type="application/x-bittorrent" />
      <torznab:attr name="seeders" value="42" />
      <torznab:attr name="peers" value="50" />
      <torznab:attr name="downloadvolumefactor" value="0" />
      <torznab:attr name="imdbid" value="15239678" />
      <torznab:attr name="tmdbid" value="693134" />
      <torznab:attr name="minimumseedtime" value="172800" />
      <torznab:attr name="category" value="2000" />
    </item>
  </channel>
</rss>`))
		case "/dl/991.torrent":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(validTorrent)
		case "/dl/bad.torrent":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>login required</html>"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	plug := &torznabPlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "tz-1",
		Name:    "Prowlarr Main",
		Type:    "torznab",
		BaseURL: srv.URL + "/api",
		Token:   "secret-key",
		Extra:   map[string]any{"mode": "torznab", "provider_label": "hdsky"},
	})
	if err != nil {
		t.Fatalf("NewInstance: %v", err)
	}
	inst := rawInst.(*torznabInstance)

	diag, err := inst.DiagnoseSource(context.Background())
	if err != nil || !diag.OK || diag.SampleCount != 1 {
		t.Fatalf("DiagnoseSource unexpected: diag=%+v err=%v", diag, err)
	}

	res, err := inst.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{
		Kind:   "movie",
		Query:  "Dune",
		IMDbID: "tt15239678",
	})
	if err != nil || len(res.Items) != 1 {
		t.Fatalf("SearchSources failed: res=%+v err=%v", res, err)
	}
	it := res.Items[0]
	if it.Provider != "hdsky" || it.IMDbID != "tt15239678" || it.TMDBID != 693134 || it.Category != "movie" {
		t.Fatalf("unexpected item metadata: %+v", it)
	}
	if it.Seeders == nil || *it.Seeders != 42 || it.Leechers == nil || *it.Leechers != 8 {
		t.Fatalf("unexpected seeders/leechers: %+v", it)
	}
	if it.DownloadFactor == nil || *it.DownloadFactor != 0 {
		t.Fatalf("expected free download factor 0, got %+v", it.DownloadFactor)
	}
	if it.HitAndRun == nil || !*it.HitAndRun {
		t.Fatalf("expected explicit H&R true from minimumseedtime")
	}

	payload, err := inst.FetchSourcePayload(context.Background(), vfsplugin.SourcePayloadRequest{DownloadURL: it.DownloadURL})
	if err != nil {
		t.Fatalf("FetchSourcePayload valid failed: %v", err)
	}
	if payload.Kind != "torrent" || len(payload.InfoHash) != 40 || payload.FileName != "movie.mkv" {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	decoded, _ := base64.StdEncoding.DecodeString(payload.PayloadB64)
	if len(decoded) != len(validTorrent) {
		t.Fatalf("decoded length mismatch")
	}

	// HTML login page must fail Bencode validation.
	if _, err := inst.FetchSourcePayload(context.Background(), vfsplugin.SourcePayloadRequest{
		DownloadURL: srv.URL + "/dl/bad.torrent",
	}); err == nil || !strings.Contains(err.Error(), "Bencode") {
		t.Fatalf("expected Bencode validation error for HTML page, got %v", err)
	}
}
