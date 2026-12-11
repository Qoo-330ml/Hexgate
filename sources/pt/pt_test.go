package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestNexusPHPDeclarativeSearchHRAndPayload(t *testing.T) {
	infoDict := "d6:lengthi4096e4:name12:ep01.mkv.txt12:piece lengthi16384e6:pieces20:12345678901234567890e"
	validTorrent := []byte("d4:info" + infoDict + "e")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/torrents.php":
			if r.Header.Get("Cookie") != "c_secure_uid=1" {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<html><body><form action="takelogin.php">请先登录</form></body></html>`))
				return
			}
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><body>
<table class="torrents">
  <tr>
    <td>Cat</td>
    <td>
      <a href="details.php?id=5566" title="The.Bear.S03E01.2160p.WEB-DL.H265.DV-TEST"><b>The.Bear.S03E01</b></a>
      <img class="pro_free" alt="Free" />
      <img class="hitandrun" alt="H&R" />
      <br/>熊家餐馆 第三季 第01集 中字
      <a href="https://www.imdb.com/title/tt14452776/">IMDb</a>
      <a href="download.php?id=5566">DL</a>
    </td>
    <td><span title="2026-12-08 20:30:00">2小时前</span></td>
    <td>4.25 GB</td>
    <td>128</td>
    <td>12</td>
  </tr>
  <tr>
    <td>Cat</td>
    <td>
      <a href="details.php?id=5567">Normal.Movie.2025.1080p.BluRay</a>
      <a href="download.php?id=5567">DL</a>
    </td>
    <td>2026-12-08 18:00:00</td>
    <td>10.5 GB</td>
    <td>0</td>
    <td>3</td>
  </tr>
</table>
</body></html>`))
		case "/download.php":
			if r.URL.Query().Get("passkey") != "pk123" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write(validTorrent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	plug := &ptPlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "pt-hdsky",
		Name:    "HDSky",
		Type:    "pt",
		BaseURL: srv.URL,
		Token:   "c_secure_uid=1",
		Extra: map[string]any{
			"site_id": "hdsky",
			"driver":  "nexusphp",
			"passkey": "pk123",
		},
	})
	if err != nil {
		t.Fatalf("NewInstance: %v", err)
	}
	inst := rawInst.(*ptInstance)

	res, err := inst.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{Query: "The Bear"})
	if err != nil || len(res.Items) != 2 {
		t.Fatalf("SearchSources failed: res=%+v err=%v", res, err)
	}
	it0 := res.Items[0]
	if it0.ExternalID != "5566" || it0.IMDbID != "tt14452776" {
		t.Fatalf("unexpected it0: %+v", it0)
	}
	if it0.DownloadFactor == nil || *it0.DownloadFactor != 0 {
		t.Fatalf("expected free factor 0, got %+v", it0.DownloadFactor)
	}
	if it0.HitAndRun == nil || !*it0.HitAndRun {
		t.Fatalf("expected explicit H&R true on it0")
	}
	if it0.Seeders == nil || *it0.Seeders != 128 || it0.Leechers == nil || *it0.Leechers != 12 {
		t.Fatalf("unexpected peers on it0: %+v", it0)
	}
	if it0.SizeBytes < 4*1024*1024*1024 {
		t.Fatalf("unexpected size on it0: %d", it0.SizeBytes)
	}

	// Second item has 0 seeders (explicitly 0, not nil) and H&R must remain nil (tri-state).
	it1 := res.Items[1]
	if it1.Seeders == nil || *it1.Seeders != 0 {
		t.Fatalf("expected explicit 0 seeders on it1, got %+v", it1.Seeders)
	}
	if it1.HitAndRun != nil {
		t.Fatalf("expected tri-state H&R nil when unmarked, got %v", *it1.HitAndRun)
	}

	payload, err := inst.FetchSourcePayload(context.Background(), vfsplugin.SourcePayloadRequest{DownloadURL: it0.DownloadURL})
	if err != nil || payload.Kind != "torrent" || len(payload.InfoHash) != 40 {
		t.Fatalf("FetchSourcePayload failed: payload=%+v err=%v", payload, err)
	}

	// Bad cookie must return ErrCodeAuth.
	badInstRaw, _ := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "pt-bad",
		Name:    "Bad",
		Type:    "pt",
		BaseURL: srv.URL,
		Token:   "expired",
		Extra:   map[string]any{"site_id": "hdsky", "driver": "nexusphp"},
	})
	if _, err := badInstRaw.(*ptInstance).FetchFeed(context.Background(), vfsplugin.SourceFeedRequest{}); !vfsplugin.IsAuthExpired(err) {
		t.Fatalf("expected ErrCodeAuth on login page, got %v", err)
	}
}

func TestMTeamAPISearchAndDownloadToken(t *testing.T) {
	infoDict := "d6:lengthi2048e4:name8:film.mkv12:piece lengthi16384e6:pieces20:12345678901234567890e"
	validTorrent := []byte("d4:info" + infoDict + "e")

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/torrent/search":
			if r.Header.Get("x-api-key") != "mt-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"data": map[string]any{
					"data": []map[string]any{
						{
							"id":          "7788",
							"name":        "Oppenheimer.2023.2160p.UHD.BluRay",
							"smallDescr":  "奥本海默 4K原盘",
							"size":        "85899345920",
							"createdDate": "2026-12-08 12:00:00",
							"imdb":        "https://www.imdb.com/title/tt15398776/",
							"douban":      "https://movie.douban.com/subject/35593344/",
							"status": map[string]any{
								"seeders":  "88",
								"leechers": "5",
								"discount": "_2X_FREE",
							},
						},
					},
				},
			})
		case "/api/torrent/genDlToken":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"data": srv.URL + "/signed/7788.torrent",
			})
		case "/signed/7788.torrent":
			_, _ = w.Write(validTorrent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	plug := &ptPlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "pt-mteam",
		Name:    "M-Team",
		Type:    "pt",
		BaseURL: "https://kp.m-team.cc",
		Token:   "mt-key",
		Extra: map[string]any{
			"site_id": "mteam",
			"driver":  "mteam_api",
			"api_url": srv.URL,
		},
	})
	if err != nil {
		t.Fatalf("NewInstance mteam: %v", err)
	}
	inst := rawInst.(*ptInstance)

	res, err := inst.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{Kind: "movie", Query: "Oppenheimer"})
	if err != nil || len(res.Items) != 1 {
		t.Fatalf("M-Team search failed: res=%+v err=%v", res, err)
	}
	it := res.Items[0]
	if it.DetailURL != "https://kp.m-team.cc/detail/7788" || it.IMDbID != "tt15398776" || it.DoubanID != "35593344" {
		t.Fatalf("unexpected mteam item: %+v", it)
	}
	if it.DownloadFactor == nil || *it.DownloadFactor != 0 {
		t.Fatalf("expected _2X_FREE -> 0, got %+v", it.DownloadFactor)
	}

	payload, err := inst.FetchSourcePayload(context.Background(), vfsplugin.SourcePayloadRequest{DownloadURL: it.DownloadURL})
	if err != nil || payload.Kind != "torrent" || len(payload.InfoHash) != 40 {
		t.Fatalf("M-Team FetchSourcePayload failed: %+v err=%v", payload, err)
	}
}

func TestBuiltinPresetAutoBaseURLAndCustomYAMLOverride(t *testing.T) {
	tmp := t.TempDir()
	plug := &ptPlugin{}
	plug.SetStateDir(tmp)

	// Verify template was seeded
	if _, err := os.Stat(filepath.Join(tmp, "site-configs", "_template.yaml")); err != nil {
		t.Fatalf("expected _template.yaml to be seeded: %v", err)
	}

	// Built-in site hdsky should work even with empty BaseURL
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:    "pt-hdsky",
		Name:  "HDSky",
		Type:  "pt",
		Token: "c_secure_uid=1",
		Extra: map[string]any{"site_id": "hdsky"},
	})
	if err != nil {
		t.Fatalf("BuildInstance with builtin preset failed: %v", err)
	}
	inst := rawInst.(*ptInstance)
	if inst.baseURL != "https://hdsky.me" {
		t.Fatalf("expected builtin baseURL https://hdsky.me, got %q", inst.baseURL)
	}

	// Custom YAML override & new custom site
	customYAML := "id: mycustom\nname: My Custom PT\ndriver: nexusphp\nbase_url: https://custom.pt.example\n"
	if err := os.WriteFile(filepath.Join(tmp, "site-configs", "mycustom.yaml"), []byte(customYAML), 0o644); err != nil {
		t.Fatalf("write custom yaml: %v", err)
	}

	resp, err := plug.ExecutePluginAction(context.Background(), "list_site_catalog", nil)
	if err != nil || !resp.OK {
		t.Fatalf("list_site_catalog failed: resp=%+v err=%v", resp, err)
	}
	sites, ok := resp.Data["sites"].([]SiteConfig)
	if !ok || len(sites) < 28 {
		t.Fatalf("expected >= 28 sites in catalog, got %T len=%d", resp.Data["sites"], len(sites))
	}
	foundCustom := false
	for _, s := range sites {
		if s.ID == "mycustom" && s.BaseURL == "https://custom.pt.example" && s.Source == "custom" {
			foundCustom = true
			break
		}
	}
	if !foundCustom {
		t.Fatalf("expected custom site mycustom in catalog")
	}
}

func TestAutoRSSPasskeyDiscoveryAndETagCache(t *testing.T) {
	const fakePasskey = "0123456789abcdef0123456789abcdef"
	rssCalls := 0
	usercpCalls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/usercp.php":
			usercpCalls++
			if !strings.Contains(r.Header.Get("Cookie"), "c_secure_uid=7") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`<html><body><table><tr><td>密钥</td><td>` + fakePasskey + `</td></tr></table></body></html>`))
		case "/torrentrss.php":
			rssCalls++
			if r.URL.Query().Get("passkey") != fakePasskey {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if r.URL.Query().Get("ismalldescr") != "1" || r.URL.Query().Get("linktype") != "dl" {
				t.Errorf("unexpected auto RSS query: %s", r.URL.RawQuery)
			}
			if r.Header.Get("If-None-Match") == `"rss-v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"rss-v1"`)
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0"><channel><title>TestPT RSS</title>
<item>
  <title>Dune.Part.Two.2024.2160p.WEB-DL.DDP5.1.H.265-GP[沙丘2 中字]</title>
  <link>https://example/details.php?id=8899</link>
  <description>IMDb tt15239678</description>
  <category>Movies</category>
  <enclosure url="/download.php?id=8899&amp;passkey=` + fakePasskey + `" length="21474836480" type="application/x-bittorrent" />
  <pubDate>Tue, 10 Dec 2026 08:00:00 +0800</pubDate>
</item>
</channel></rss>`))
		case "/details.php":
			if !strings.Contains(r.Header.Get("Cookie"), "c_secure_uid=7") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`<html><body>
<h1>Dune.Part.Two.2024.2160p.WEB-DL.DDP5.1.H.265-GP</h1>
<img class="pro_free" alt="Free" />
<table><tr><td>同伴</td><td>42个做种者 | 5个下载者</td></tr></table>
<a href="https://www.imdb.com/title/tt15239678/">IMDb</a>
<a href="download.php?id=8899">下载</a>
</body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	plug := &ptPlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "pt-rss-test",
		Name:    "TestPT",
		Type:    "pt",
		BaseURL: srv.URL,
		Token:   "c_secure_uid=7",
		Extra:   map[string]any{"site_id": "testpt", "driver": "nexusphp"},
	})
	if err != nil {
		t.Fatalf("BuildInstance failed: %v", err)
	}
	inst := rawInst.(*ptInstance)

	// 1st FetchFeed: discovers passkey from usercp.php, auto-builds torrentrss.php URL, parses title+subtitle.
	res1, err := inst.FetchFeed(context.Background(), vfsplugin.SourceFeedRequest{Limit: 30})
	if err != nil {
		t.Fatalf("FetchFeed #1 failed: %v", err)
	}
	if usercpCalls != 1 || rssCalls != 1 {
		t.Fatalf("expected usercp=1 rss=1, got usercp=%d rss=%d", usercpCalls, rssCalls)
	}
	if len(res1.Items) != 1 {
		t.Fatalf("expected 1 RSS item, got %d", len(res1.Items))
	}
	it := res1.Items[0]
	if it.Title != "Dune.Part.Two.2024.2160p.WEB-DL.DDP5.1.H.265-GP" || it.Subtitle != "沙丘2 中字" {
		t.Fatalf("unexpected title/subtitle split: title=%q subtitle=%q", it.Title, it.Subtitle)
	}
	if it.IMDbID != "tt15239678" || it.ExternalID != "8899" || it.SizeBytes != 21474836480 {
		t.Fatalf("unexpected RSS item metadata: %+v", it)
	}
	if it.DownloadFactor != nil || it.HitAndRun != nil {
		t.Fatalf("expected DownloadFactor/HitAndRun nil before detail hydration, got factor=%v hr=%v", it.DownloadFactor, it.HitAndRun)
	}

	// 2nd FetchFeed: hits ETag 304 cache without re-querying usercp.php.
	res2, err := inst.FetchFeed(context.Background(), vfsplugin.SourceFeedRequest{Limit: 30})
	if err != nil {
		t.Fatalf("FetchFeed #2 (304) failed: %v", err)
	}
	if usercpCalls != 1 || rssCalls != 2 || len(res2.Items) != 0 {
		t.Fatalf("expected 304 empty items with cached passkey, got usercp=%d rss=%d items=%d", usercpCalls, rssCalls, len(res2.Items))
	}

	// GetSourceDetail: hydrates Free=0.0, H&R=false, Seeders=42, Leechers=5.
	detail, err := inst.GetSourceDetail(context.Background(), vfsplugin.SourceDetailRequest{
		ExternalID: "8899",
		DetailURL:  srv.URL + "/details.php?id=8899",
	})
	if err != nil {
		t.Fatalf("GetSourceDetail failed: %v", err)
	}
	if detail.DownloadFactor == nil || *detail.DownloadFactor != 0.0 {
		t.Fatalf("expected Free download_factor=0.0, got %v", detail.DownloadFactor)
	}
	if detail.HitAndRun == nil || *detail.HitAndRun {
		t.Fatalf("expected non-HR hit_and_run=false, got %v", detail.HitAndRun)
	}
	if detail.Seeders == nil || *detail.Seeders != 42 || detail.Leechers == nil || *detail.Leechers != 5 {
		t.Fatalf("expected seeders=42 leechers=5, got seeders=%v leechers=%v", detail.Seeders, detail.Leechers)
	}
}

func TestDiscoverRSSActionInstanceAndPluginLevel(t *testing.T) {
	const fakePasskey = "abcdef0123456789abcdef0123456789"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/usercp.php":
			// Simulate a site whose usercp omits passkey, testing fallback to /getrss.php.
			_, _ = w.Write([]byte(`<html><body>no key here</body></html>`))
		case "/getrss.php":
			_, _ = w.Write([]byte(`<html><body><a href="/torrentrss.php?rows=50&passkey=` + fakePasskey + `">RSS</a></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plug := &ptPlugin{}
	// 1. Plugin-level discover_rss before saving instance.
	pluginResp, err := plug.ExecutePluginAction(context.Background(), "discover_rss", map[string]any{
		"site_id":  "hdsky",
		"driver":   "nexusphp",
		"base_url": srv.URL,
		"token":    "c_secure_uid=1",
	})
	if err != nil {
		t.Fatalf("ExecutePluginAction(discover_rss) failed: %v", err)
	}
	if !pluginResp.OK || pluginResp.Data["passkey"] != fakePasskey {
		t.Fatalf("unexpected plugin discover_rss response: %+v", pluginResp)
	}
	autoURL, _ := pluginResp.Data["auto_rss_url"].(string)
	if !strings.Contains(autoURL, "/torrentrss.php?") || !strings.Contains(autoURL, "passkey="+fakePasskey) {
		t.Fatalf("unexpected auto_rss_url: %q", autoURL)
	}

	// 2. Instance-level discover_rss action.
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "pt-hdsky",
		Name:    "HDSky",
		Type:    "pt",
		BaseURL: srv.URL,
		Token:   "c_secure_uid=1",
		Extra:   map[string]any{"site_id": "hdsky", "driver": "nexusphp"},
	})
	if err != nil {
		t.Fatalf("BuildInstance failed: %v", err)
	}
	inst := rawInst.(*ptInstance)
	defer inst.Close()
	instResp, err := inst.ExecuteAction(context.Background(), "discover_rss", map[string]any{"force": true})
	if err != nil {
		t.Fatalf("ExecuteAction(discover_rss) failed: %v", err)
	}
	if !instResp.OK || instResp.Data["passkey"] != fakePasskey || instResp.Data["feed_channel"] != "auto_rss" {
		t.Fatalf("unexpected instance discover_rss response: %+v", instResp)
	}
}

func TestDiscoverPasskeyWithHTMLEntityAndParentheticalHint(t *testing.T) {
	const fakePasskey = "11223344556677889900aabbccddeeff"
	cases := []struct {
		name string
		html string
	}{
		{
			name: "hhanclub_nbsp_chinese_hint",
			html: `<html><body><div class='home-info-sub-table'><span class='setting-text'>密钥&nbsp;(点击复制)</span><span><span class='cursor-pointer' onclick='doCopyLink("` + fakePasskey + `")'>` + fakePasskey + `</span></span></div></body></html>`,
		},
		{
			name: "english_click_to_copy_hint",
			html: `<html><body><tr><td>Passkey&nbsp;(Click to copy)</td><td>` + fakePasskey + `</td></tr></body></html>`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/usercp.php" {
					_, _ = w.Write([]byte(tc.html))
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()

			plug := &ptPlugin{}
			resp, err := plug.ExecutePluginAction(context.Background(), "discover_rss", map[string]any{
				"site_id":  "hhanclub",
				"driver":   "nexusphp",
				"base_url": srv.URL,
				"token":    "c_secure_uid=1",
			})
			if err != nil {
				t.Fatalf("discover_rss failed: %v", err)
			}
			if !resp.OK || resp.Data["passkey"] != fakePasskey {
				t.Fatalf("expected passkey %q, got %+v", fakePasskey, resp)
			}
		})
	}
}

func TestDiscoverRSSActionDiagnosesAnnouncementRedirectWhenDisabledOrCaptcha(t *testing.T) {
	confirmHits := 0
	var captchaMode bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			confirmHits++
			_, _ = w.Write([]byte(`"ok"`))
			return
		}
		switch r.URL.Path {
		case "/usercp.php", "/getrss.php":
			http.Redirect(w, r, "/index.php?returnto="+strings.TrimPrefix(r.URL.Path, "/"), http.StatusFound)
		case "/index.php":
			if captchaMode {
				_, _ = w.Write([]byte(`<html><body><form action="/index.php" method="post">我已知悉以上公告内容 <input name="captcha"/><button type="submit">确定</button></form></body></html>`))
				return
			}
			_, _ = w.Write([]byte(`<html><body><form action="/index.php" method="post">我已知悉以上公告内容 <input type="submit" value="确定"/></form></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plug := &ptPlugin{}
	// 1. Disabled switch must not submit confirmation and must diagnose announcement.
	_, err := plug.ExecutePluginAction(context.Background(), "discover_rss", map[string]any{
		"site_id":                   "pter",
		"driver":                    "nexusphp",
		"base_url":                  srv.URL,
		"token":                     "c_secure_uid=1",
		"auto_confirm_announcement": false,
	})
	if err == nil || !strings.Contains(err.Error(), "强制公告") {
		t.Fatalf("expected mandatory announcement diagnostic when disabled, got: %v", err)
	}
	if confirmHits != 0 {
		t.Fatalf("expected 0 confirm POSTs when disabled, got %d", confirmHits)
	}

	// 2. CAPTCHA-gated announcement must never be auto-confirmed even when enabled.
	captchaMode = true
	_, err = plug.ExecutePluginAction(context.Background(), "discover_rss", map[string]any{
		"site_id":                   "pter",
		"driver":                    "nexusphp",
		"base_url":                  srv.URL,
		"token":                     "c_secure_uid=1",
		"auto_confirm_announcement": true,
	})
	if err == nil || !strings.Contains(err.Error(), "验证码") {
		t.Fatalf("expected captcha diagnostic, got: %v", err)
	}
	if confirmHits != 0 {
		t.Fatalf("expected 0 confirm POSTs when captcha present, got %d", confirmHits)
	}
}

func TestAutoConfirmAnnouncementPTerAJAXAndSearchRetry(t *testing.T) {
	const fakePasskey = "aa11bb22cc33dd44ee55ff6677889900"
	var mu sync.Mutex
	confirmed := false
	confirmCalls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		isConfirmed := confirmed
		mu.Unlock()

		if r.URL.Path == "/index.php" && r.Method == http.MethodPost {
			_ = r.ParseForm()
			if r.FormValue("do") == "confirm-news" {
				mu.Lock()
				confirmed = true
				confirmCalls++
				mu.Unlock()
				_, _ = w.Write([]byte(`"ok"`))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		if !isConfirmed && (r.URL.Path == "/usercp.php" || r.URL.Path == "/torrents.php") {
			http.Redirect(w, r, "/index.php?returnto="+strings.TrimPrefix(r.URL.Path, "/"), http.StatusFound)
			return
		}

		switch r.URL.Path {
		case "/index.php":
			_, _ = w.Write([]byte(`<html><body><div>最近消息：2026 新站规通知</div><span>我已知悉以上公告内容</span><script>jQuery.post('index.php', { do: "confirm-news" })</script></body></html>`))
		case "/usercp.php":
			_, _ = w.Write([]byte(`<html><body><table><tr><td>密钥</td><td>` + fakePasskey + `</td></tr></table></body></html>`))
		case "/torrents.php":
			_, _ = w.Write([]byte(`<html><body><table class="torrents"><tr><td><a href="details.php?id=99">Test.Movie.2026.1080p</a></td><td><a href="download.php?id=99">DL</a></td><td>2.5 GiB</td></tr></table></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plug := &ptPlugin{}
	// Test generic AJAX detection on a custom site without builtin AnnouncementConfirm rule.
	resp, err := plug.ExecutePluginAction(context.Background(), "discover_rss", map[string]any{
		"site_id":  "custom_ajax_site",
		"driver":   "nexusphp",
		"base_url": srv.URL,
		"token":    "c_secure_uid=1",
	})
	if err != nil {
		t.Fatalf("discover_rss failed: %v", err)
	}
	if !resp.OK || resp.Data["passkey"] != fakePasskey || resp.Data["announcement_confirmed"] != true {
		t.Fatalf("unexpected discover_rss response: %+v", resp)
	}
	if confirmCalls != 1 {
		t.Fatalf("expected 1 confirm call, got %d", confirmCalls)
	}

	// Reset server state and test PTerClub preset during SearchSources (/torrents.php).
	mu.Lock()
	confirmed = false
	confirmCalls = 0
	mu.Unlock()

	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "pt-pterclub",
		Name:    "PTerClub",
		Type:    "pt",
		BaseURL: srv.URL,
		Token:   "c_secure_uid=1",
		Extra:   map[string]any{"site_id": "pter", "driver": "nexusphp"},
	})
	if err != nil {
		t.Fatalf("BuildInstance failed: %v", err)
	}
	inst := rawInst.(*ptInstance)
	defer inst.Close()

	searchResp, err := inst.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{Query: "Test.Movie"})
	if err != nil {
		t.Fatalf("SearchSources failed after announcement redirect: %v", err)
	}
	if len(searchResp.Items) != 1 || searchResp.Items[0].ExternalID != "99" {
		t.Fatalf("unexpected search items after confirm: %+v", searchResp.Items)
	}
	if confirmCalls != 1 {
		t.Fatalf("expected 1 confirm call during search, got %d", confirmCalls)
	}
}

func TestAutoConfirmAnnouncementGenericHTMLForm(t *testing.T) {
	const fakePasskey = "1234567890abcdef1234567890abcdef"
	confirmed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/confirm.php" && r.Method == http.MethodPost {
			_ = r.ParseForm()
			if r.FormValue("readed") == "1" && r.FormValue("confirm_news") == "yes" {
				confirmed = true
				http.Redirect(w, r, "/index.php", http.StatusFound)
				return
			}
		}
		if !confirmed && r.URL.Path == "/usercp.php" {
			http.Redirect(w, r, "/index.php?returnto=usercp.php", http.StatusFound)
			return
		}
		switch r.URL.Path {
		case "/index.php":
			_, _ = w.Write([]byte(`<html><body><form action="/confirm.php" method="post"><input type="hidden" name="readed" value="1"/><input type="checkbox" name="confirm_news" value="yes" checked/>我已知悉以上公告内容<button type="submit">确定</button></form></body></html>`))
		case "/usercp.php":
			_, _ = w.Write([]byte(`<html><body><table><tr><td>Passkey</td><td>` + fakePasskey + `</td></tr></table></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plug := &ptPlugin{}
	resp, err := plug.ExecutePluginAction(context.Background(), "discover_rss", map[string]any{
		"site_id":  "custom_form_site",
		"driver":   "nexusphp",
		"base_url": srv.URL,
		"token":    "c_secure_uid=1",
	})
	if err != nil {
		t.Fatalf("discover_rss with generic HTML form failed: %v", err)
	}
	if !resp.OK || resp.Data["passkey"] != fakePasskey || resp.Data["announcement_confirmed"] != true {
		t.Fatalf("unexpected generic form response: %+v", resp)
	}
}

func TestAutoConfirmAnnouncementHHanClubFetchURLSearchParams(t *testing.T) {
	var confirmCalls int
	var gotType, gotNotifyID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read.php":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			_ = r.ParseForm()
			gotType = r.FormValue("type")
			gotNotifyID = r.FormValue("notify_id")
			if gotType == "read_notify" && gotNotifyID == "119" {
				confirmCalls++
				_, _ = w.Write([]byte(`{"status":"ok"}`))
				return
			}
			http.Error(w, "bad params", http.StatusBadRequest)
		case "/torrents.php":
			popup := ""
			if confirmCalls == 0 {
				popup = `<script>
let interval = 10;
window.onload = () => {
  let lay_index = layer.confirm(` + "`" + `<div style="display:flex"><a href="javascript: klappe_news('a119')">2026.08.15 - <b>四周年站庆活动公告</b></a></div>` + "`" + `, { skin: 'layui-custom-notify' });
  document.querySelector('.layui-custom-notify .layui-layer-btn').innerHTML = ` + "`" + `<input type="checkbox" id="confirm_notify_select"><label for="confirm_notify_select">我已完整阅读并同意</label><button id="notify_confirm" onclick="submitConfirm(lay_index)">10 S</button>` + "`" + `;
};
function submitConfirm(index) {
  if (!jQuery('#confirm_notify_select').is(":checked")) return;
  var s = new URLSearchParams();
  s.append("type","read_notify");
  s.append("notify_id", 119);
  fetch('read.php', {
    method: "post",
    body: s
  }).then(res => {
    layer.close(index);
  });
}
</script>`
			}
			_, _ = w.Write([]byte(`<html><body>
<table class="torrents">
<tr>
  <td class="rowfollow"><a href="details.php?id=8881"><b>Test.Show.S01E01.1080p</b></a></td>
  <td class="rowfollow"><a href="download.php?id=8881">DL</a></td>
  <td class="rowfollow">2.5 GB</td>
  <td class="rowfollow">20</td>
  <td class="rowfollow">1</td>
</tr>
</table>` + popup + `</body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plug := &ptPlugin{}
	rawInst, err := plug.BuildInstance(context.Background(), vfsplugin.InstanceConfig{
		ID:      "pt-hhanclub-test",
		Name:    "HHanClub",
		Type:    "pt",
		BaseURL: srv.URL,
		Token:   "c_secure_uid=1; c_secure_pass=abc",
		Extra: map[string]any{
			"site_id": "hhanclub",
			"driver":  "nexusphp",
		},
	})
	if err != nil {
		t.Fatalf("BuildInstance failed: %v", err)
	}
	inst := rawInst.(*ptInstance)
	defer inst.Close()

	searchResp, err := inst.SearchSources(context.Background(), vfsplugin.SourceSearchRequest{Query: "Test.Show"})
	if err != nil {
		t.Fatalf("SearchSources with HHanClub popup failed: %v", err)
	}
	if confirmCalls != 1 {
		t.Fatalf("expected 1 confirmation POST to /read.php, got %d (type=%q notify_id=%q)", confirmCalls, gotType, gotNotifyID)
	}
	if len(searchResp.Items) != 1 || searchResp.Items[0].ExternalID != "8881" {
		t.Fatalf("unexpected items after HHanClub confirm: %+v", searchResp.Items)
	}
}

func TestAutoConfirmAnnouncementFetchJSONBody(t *testing.T) {
	fakePasskey := "fedcba9876543210fedcba9876543210"
	var confirmed bool
	var gotContentType string
	var gotBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/confirm-news" && r.Method == http.MethodPost {
			gotContentType = r.Header.Get("Content-Type")
			raw, _ := io.ReadAll(r.Body)
			gotBody = string(raw)
			if strings.Contains(gotBody, `"confirm_announcement"`) && strings.Contains(gotBody, `42`) {
				confirmed = true
				_, _ = w.Write([]byte(`{"ok":true}`))
				return
			}
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if !confirmed && r.URL.Path == "/usercp.php" {
			http.Redirect(w, r, "/index.php?returnto=usercp.php", http.StatusFound)
			return
		}
		switch r.URL.Path {
		case "/index.php":
			_, _ = w.Write([]byte(`<html><body><div>请阅读完公告后点击确认</div><script>
function ack() {
  fetch('/api/confirm-news', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ action: 'confirm_announcement', id: 42 })
  }).then(() => location.reload());
}
</script></body></html>`))
		case "/usercp.php":
			_, _ = w.Write([]byte(`<html><body><table><tr><td>Passkey</td><td>` + fakePasskey + `</td></tr></table></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plug := &ptPlugin{}
	resp, err := plug.ExecutePluginAction(context.Background(), "discover_rss", map[string]any{
		"site_id":  "custom_fetch_json",
		"driver":   "nexusphp",
		"base_url": srv.URL,
		"token":    "c_secure_uid=1",
	})
	if err != nil {
		t.Fatalf("discover_rss with fetch JSON failed: %v", err)
	}
	if !resp.OK || resp.Data["passkey"] != fakePasskey || resp.Data["announcement_confirmed"] != true {
		t.Fatalf("unexpected fetch JSON response: %+v", resp)
	}
	if !strings.Contains(strings.ToLower(gotContentType), "application/json") {
		t.Fatalf("expected application/json Content-Type, got %q (body=%s)", gotContentType, gotBody)
	}
}

func TestAutoConfirmAnnouncementJQueryAjax(t *testing.T) {
	fakePasskey := "00112233445566778899aabbccddeeff"
	var confirmed bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ajax.php" && r.Method == http.MethodPost {
			_ = r.ParseForm()
			if r.FormValue("do") == "confirm_news" && r.FormValue("id") == "7" {
				confirmed = true
				_, _ = w.Write([]byte(`ok`))
				return
			}
			http.Error(w, "bad ajax", http.StatusBadRequest)
			return
		}
		if !confirmed && r.URL.Path == "/usercp.php" {
			http.Redirect(w, r, "/index.php?returnto=usercp.php", http.StatusFound)
			return
		}
		switch r.URL.Path {
		case "/index.php":
			_, _ = w.Write([]byte(`<html><body><div>我已知悉以上公告内容</div><script>
$('#btn').on('click', function() {
  $.ajax({
    url: 'ajax.php',
    type: 'POST',
    data: { do: 'confirm_news', id: 7 },
    success: function(res) {
      if (res === 'ok') { location.reload(); }
    }
  });
});
</script></body></html>`))
		case "/usercp.php":
			_, _ = w.Write([]byte(`<html><body><table><tr><td>Passkey</td><td>` + fakePasskey + `</td></tr></table></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plug := &ptPlugin{}
	resp, err := plug.ExecutePluginAction(context.Background(), "discover_rss", map[string]any{
		"site_id":  "custom_jquery_ajax",
		"driver":   "nexusphp",
		"base_url": srv.URL,
		"token":    "c_secure_uid=1",
	})
	if err != nil {
		t.Fatalf("discover_rss with $.ajax failed: %v", err)
	}
	if !resp.OK || resp.Data["passkey"] != fakePasskey || resp.Data["announcement_confirmed"] != true {
		t.Fatalf("unexpected $.ajax response: %+v", resp)
	}
}

func TestAutoConfirmAnnouncementGETLink(t *testing.T) {
	fakePasskey := "11223344556677889900aabbccddeeff"
	var confirmed bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.php" && r.URL.Query().Get("action") == "confirm_news" && r.URL.Query().Get("id") == "9" {
			confirmed = true
			http.Redirect(w, r, "/index.php", http.StatusFound)
			return
		}
		if !confirmed && r.URL.Path == "/usercp.php" {
			http.Redirect(w, r, "/index.php?returnto=usercp.php", http.StatusFound)
			return
		}
		switch r.URL.Path {
		case "/index.php":
			_, _ = w.Write([]byte(`<html><body>
<p>站点公告：请阅读后点击确认。</p>
<a href="https://wiki.example.com/rules">站点规则</a>
<a href="index.php?action=confirm_news&amp;id=9">我已知悉以上公告内容</a>
</body></html>`))
		case "/usercp.php":
			_, _ = w.Write([]byte(`<html><body><table><tr><td>Passkey</td><td>` + fakePasskey + `</td></tr></table></body></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	plug := &ptPlugin{}
	resp, err := plug.ExecutePluginAction(context.Background(), "discover_rss", map[string]any{
		"site_id":  "custom_get_link",
		"driver":   "nexusphp",
		"base_url": srv.URL,
		"token":    "c_secure_uid=1",
	})
	if err != nil {
		t.Fatalf("discover_rss with GET link failed: %v", err)
	}
	if !resp.OK || resp.Data["passkey"] != fakePasskey || resp.Data["announcement_confirmed"] != true {
		t.Fatalf("unexpected GET link response: %+v", resp)
	}
}

func TestAnnouncementParsersIgnoreUnrelatedScriptsAndLinks(t *testing.T) {
	// Login page with confirm_resend.php and HDFans post-reward/post-like scripts must not match.
	hdfansLikeHTML := `<html><body>
<a href="confirm_resend.php">重发确认邮件</a>
<a href="news.php?action=edit&id=1">编辑公告</a>
<script>
jQuery.post("plugin/post-like", { post_id: 10 }, function() {});
$.ajax({ url: "plugin/post-reward", type: "POST", data: { post_id: 10 } });
fetch("plugin/sticky-promotion", { method: "POST", body: "torrent_id=1" });
</script>
</body></html>`

	if isMandatoryAnnouncementPage(nil, hdfansLikeHTML) {
		t.Fatalf("unrelated page should not be classified as mandatory announcement page")
	}
	if req := detectAJAXAnnouncementConfirm("https://hdfans.org/index.php", hdfansLikeHTML); req != nil {
		t.Fatalf("$.post parser should ignore unrelated plugin/post-like: %+v", req)
	}
	if req := detectJQueryAjaxAnnouncementConfirm("https://hdfans.org/index.php", hdfansLikeHTML); req != nil {
		t.Fatalf("$.ajax parser should ignore unrelated plugin/post-reward: %+v", req)
	}
	if req := detectFetchAnnouncementConfirm("https://hdfans.org/index.php", hdfansLikeHTML); req != nil {
		t.Fatalf("fetch parser should ignore unrelated plugin/sticky-promotion: %+v", req)
	}
	if req := detectLinkAnnouncementConfirm("https://hdfans.org/index.php", hdfansLikeHTML); req != nil {
		t.Fatalf("link parser should ignore confirm_resend.php and edit links: %+v", req)
	}
}
