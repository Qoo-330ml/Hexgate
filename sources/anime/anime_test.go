package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestMikanSearchAndFeedParsing(t *testing.T) {
	const mikanXML = `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0">
  <channel>
    <title>Mikan Project - Search</title>
    <item>
      <guid isPermaLink="false">[LoliHouse] Frieren - 01 [WebRip 1080p HEVC-10bit AAC][简繁内封字幕]</guid>
      <link>https://mikanani.me/Home/Episode/0123456789abcdef0123456789abcdef01234567</link>
      <title>[LoliHouse] 葬送的芙莉莲 / Sousou no Frieren - 01 [WebRip 1080p HEVC-10bit AAC][简繁内封字幕]</title>
      <torrent xmlns="https://mikanani.me/0.1/">
        <link>https://mikanani.me/Home/Episode/0123456789abcdef0123456789abcdef01234567</link>
        <contentLength>734003200</contentLength>
        <pubDate>2025-10-01T15:30:00.000</pubDate>
      </torrent>
      <enclosure type="application/x-bittorrent" length="734003200" url="https://mikanani.me/Download/20251001/0123456789abcdef0123456789abcdef01234567.torrent" />
    </item>
    <item>
      <guid isPermaLink="false">[OtherGroup] Frieren - 01 [720p]</guid>
      <link>https://mikanani.me/Home/Episode/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa</link>
      <title>[OtherGroup] 葬送的芙莉莲 - 01 [720p]</title>
      <enclosure type="application/x-bittorrent" length="300000000" url="https://mikanani.me/Download/20251001/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.torrent" />
    </item>
  </channel>
</rss>`

	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.Query().Get("searchstr")
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(mikanXML))
	}))
	defer srv.Close()

	plug := &animePlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "anime-mikan",
		Name:    "蜜柑计划",
		Type:    "anime",
		BaseURL: srv.URL,
		Extra: map[string]any{
			"site":             "mikan",
			"subgroups":        "LoliHouse,ANi",
			"exclude_keywords": "720p",
		},
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	inst := rawInst.(*animeInstance)

	res, err := inst.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{
		Query: "葬送的芙莉莲",
		Limit: 20,
	})
	if err != nil {
		t.Fatalf("SearchSources: %v", err)
	}
	if gotPath != "/RSS/Search" || gotQuery != "葬送的芙莉莲" {
		t.Fatalf("unexpected mikan request path=%q searchstr=%q", gotPath, gotQuery)
	}
	if len(res.Items) != 1 {
		t.Fatalf("expected 1 filtered item, got %d", len(res.Items))
	}
	it := res.Items[0]
	if it.SourceKind != "torrent" || it.Provider != "mikan" || it.Category != "anime" {
		t.Fatalf("unexpected item classification: %+v", it)
	}
	if it.InfoHash != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("expected extracted mikan infohash, got %q", it.InfoHash)
	}
	if it.SizeBytes != 734003200 {
		t.Fatalf("expected size 734003200, got %d", it.SizeBytes)
	}
	if it.DownloadFactor == nil || *it.DownloadFactor != 0 {
		t.Fatalf("expected free download factor=0 for public BT, got %v", it.DownloadFactor)
	}
	if it.HitAndRun == nil || *it.HitAndRun {
		t.Fatalf("expected HitAndRun=false for public BT, got %v", it.HitAndRun)
	}
	if it.PublishedAt == 0 {
		t.Fatalf("expected parsed mikan torrent pubDate")
	}
}

func TestNyaaNamespaceParsing(t *testing.T) {
	const nyaaXML = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:nyaa="https://nyaa.si/xmlns/nyaa">
  <channel>
    <title>Nyaa - Home - Torrent File RSS</title>
    <item>
      <title>[SubsPlease] Dandadan - 05 (1080p) [ABCDEF12].mkv</title>
      <link>https://nyaa.si/download/1899999.torrent</link>
      <guid isPermaLink="true">https://nyaa.si/view/1899999</guid>
      <pubDate>Thu, 31 Oct 2024 16:00:05 -0000</pubDate>
      <nyaa:seeders>328</nyaa:seeders>
      <nyaa:leechers>14</nyaa:leechers>
      <nyaa:downloads>4500</nyaa:downloads>
      <nyaa:infoHash>ABCDEF0123456789ABCDEF0123456789ABCDEF01</nyaa:infoHash>
      <nyaa:categoryId>1_2</nyaa:categoryId>
      <nyaa:category>Anime - English-translated</nyaa:category>
      <nyaa:size>1.4 GiB</nyaa:size>
      <nyaa:trusted>Yes</nyaa:trusted>
      <nyaa:remake>No</nyaa:remake>
    </item>
  </channel>
</rss>`

	var gotRawQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRawQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(nyaaXML))
	}))
	defer srv.Close()

	plug := &animePlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "anime-nyaa",
		Name:    "Nyaa",
		Type:    "anime",
		BaseURL: srv.URL,
		Extra: map[string]any{
			"site":          "nyaa",
			"nyaa_category": "1_2",
			"nyaa_filter":   "2",
		},
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	inst := rawInst.(*animeInstance)

	res, err := inst.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{Query: "Dandadan"})
	if err != nil {
		t.Fatalf("SearchSources: %v", err)
	}
	if !strings.Contains(gotRawQuery, "page=rss") || !strings.Contains(gotRawQuery, "c=1_2") || !strings.Contains(gotRawQuery, "f=2") || !strings.Contains(gotRawQuery, "q=Dandadan") {
		t.Fatalf("unexpected nyaa query: %q", gotRawQuery)
	}
	if len(res.Items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(res.Items))
	}
	it := res.Items[0]
	if it.Seeders == nil || *it.Seeders != 328 {
		t.Fatalf("expected seeders=328, got %v", it.Seeders)
	}
	if it.Leechers == nil || *it.Leechers != 14 {
		t.Fatalf("expected leechers=14, got %v", it.Leechers)
	}
	if it.InfoHash != "abcdef0123456789abcdef0123456789abcdef01" {
		t.Fatalf("unexpected infohash: %q", it.InfoHash)
	}
	if it.SizeBytes < 1400*1024*1024 || it.SizeBytes > 1600*1024*1024 {
		t.Fatalf("unexpected parsed nyaa size: %d", it.SizeBytes)
	}
	if it.DetailURL != "https://nyaa.si/view/1899999" || it.DownloadURL != "https://nyaa.si/download/1899999.torrent" {
		t.Fatalf("unexpected nyaa urls: detail=%q dl=%q", it.DetailURL, it.DownloadURL)
	}
	if it.DownloadFactor == nil || *it.DownloadFactor != 0 || it.HitAndRun == nil || *it.HitAndRun {
		t.Fatalf("expected public BT free/no-HR flags")
	}
}

func TestDMHYMagnetParsingAndPayload(t *testing.T) {
	const dmhyXML = `<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0">
  <channel>
    <title>動漫花園資源網</title>
    <item>
      <title>[ANi] 胆大党 - 01 [1080P][Baha][WEB-DL][AAC AVC][CHT]</title>
      <link>https://share.dmhy.org/topics/view/680001.html</link>
      <pubDate>Thu, 03 Oct 2024 17:05:00 +0800</pubDate>
      <author>ANi</author>
      <category>動畫</category>
      <enclosure url="magnet:?xt=urn:btih:11223344556677889900aabbccddeeff11223344&amp;dn=ANi" type="application/x-bittorrent" />
    </item>
  </channel>
</rss>`

	var gotPath, gotKeyword string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKeyword = r.URL.Query().Get("keyword")
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(dmhyXML))
	}))
	defer srv.Close()

	plug := &animePlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "anime-dmhy",
		Name:    "动漫花园",
		Type:    "anime",
		BaseURL: srv.URL,
		Extra: map[string]any{
			"site": "dmhy",
		},
	})
	if err != nil {
		t.Fatalf("BuildInstance: %v", err)
	}
	inst := rawInst.(*animeInstance)

	res, err := inst.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{Query: "胆大党"})
	if err != nil {
		t.Fatalf("SearchSources: %v", err)
	}
	if gotPath != "/topics/rss/rss.xml" || gotKeyword != "胆大党" {
		t.Fatalf("unexpected dmhy search request path=%q keyword=%q", gotPath, gotKeyword)
	}
	if len(res.Items) != 1 {
		t.Fatalf("expected 1 dmhy item, got %d", len(res.Items))
	}
	it := res.Items[0]
	if it.SourceKind != "magnet" || it.Provider != "dmhy" || it.Category != "anime" {
		t.Fatalf("unexpected dmhy item: %+v", it)
	}
	if it.InfoHash != "11223344556677889900aabbccddeeff11223344" {
		t.Fatalf("unexpected infohash: %q", it.InfoHash)
	}

	payload, err := inst.FetchSourcePayload(context.Background(), vfsplugin.SourcePayloadRequest{
		DownloadURL: it.DownloadURL,
	})
	if err != nil {
		t.Fatalf("FetchSourcePayload: %v", err)
	}
	if payload.Kind != "magnet" || payload.InfoHash != "11223344556677889900aabbccddeeff11223344" {
		t.Fatalf("unexpected magnet payload: %+v", payload)
	}
}

func TestCustomRSSDefaultBaseURLAndTorrentPayload(t *testing.T) {
	// Minimal valid single-file torrent Bencode: d4:infod6:lengthi1024e4:name10:sample.mkv12:piece lengthi16384e6:pieces20:01234567890123456789ee
	const sampleTorrent = "d4:infod6:lengthi1024e4:name10:sample.mkv12:piece lengthi16384e6:pieces20:01234567890123456789ee"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/my.torrent":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write([]byte(sampleTorrent))
		case "/redirect-magnet":
			w.Header().Set("Location", "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	plug := &animePlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:   "anime-default",
		Name: "默认蜜柑",
		Type: "anime",
		Extra: map[string]any{
			"site":           "mikan",
			"custom_rss_url": "https://mikanani.me/RSS/MyBangumi?token=demo",
			"proxy_url":      "direct",
		},
	})
	if err != nil {
		t.Fatalf("BuildInstance with default base_url: %v", err)
	}
	inst := rawInst.(*animeInstance)
	if inst.baseURL != "https://mikanani.me" {
		t.Fatalf("expected default mikan baseURL, got %q", inst.baseURL)
	}
	if got := inst.buildFeedURL(); got != "https://mikanani.me/RSS/MyBangumi?token=demo" {
		t.Fatalf("expected custom RSS URL for feed, got %q", got)
	}
	if got := inst.buildSearchURL("Frieren"); got != "https://mikanani.me/RSS/Search?searchstr=Frieren" {
		t.Fatalf("expected site search URL even when custom_rss_url is set, got %q", got)
	}

	torrentPayload, err := inst.FetchSourcePayload(context.Background(), vfsplugin.SourcePayloadRequest{
		DownloadURL: srv.URL + "/my.torrent",
	})
	if err != nil {
		t.Fatalf("FetchSourcePayload torrent: %v", err)
	}
	if torrentPayload.Kind != "torrent" || torrentPayload.FileName != "sample.mkv" || torrentPayload.SizeBytes != 1024 || torrentPayload.InfoHash == "" {
		t.Fatalf("unexpected torrent payload: %+v", torrentPayload)
	}

	redirPayload, err := inst.FetchSourcePayload(context.Background(), vfsplugin.SourcePayloadRequest{
		DownloadURL: srv.URL + "/redirect-magnet",
	})
	if err != nil {
		t.Fatalf("FetchSourcePayload magnet redirect: %v", err)
	}
	if redirPayload.Kind != "magnet" || redirPayload.InfoHash != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("unexpected magnet redirect payload: %+v", redirPayload)
	}
}

