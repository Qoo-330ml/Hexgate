package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
