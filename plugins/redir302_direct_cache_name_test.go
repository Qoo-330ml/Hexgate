package plugins

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDirectCacheItemNameFallbacksAndEmbyTitles(t *testing.T) {
	now := time.Now()
	r := &Redir302{
		StandardSTRMHost: "192.168.10.50:8096",
	}

	// 1. 仅 pickcode 缓存且 entry.fileName 为空，但直链 URL 包含真实文件名
	r.downloadCache.Store("__pickcode:pc001|ua=SenPlayer/6.4.3", &downloadURLCacheEntry{
		url:         "https://cdnfhnfile.115cdn.net/6805abc/%E4%B8%89%E4%BD%93.S01E01.2160p.mkv?t=1999999999",
		createdAt:   now,
		expiresAt:   now.Add(2 * time.Hour),
		fileName:    "",
		driverName:  "Qoo 支付宝小程序",
		driverType:  "cookie",
		accountName: "Qoo 支付宝小程序",
	})

	// 2. PlaybackInfo 写入低优先级名称，再被 Emby Item 详情高优先级片名升级，
	// 之后再次收到 PlaybackInfo 低优先级名称也不会覆盖高优先级片名。
	playbackBody := []byte(`{
		"MediaSources": [
			{
				"Id": "ms1",
				"Name": "三体.S01E01.2160p",
				"Path": "http://192.168.10.50:8096/strm/api/302?pickcode=pc001"
			}
		]
	}`)
	r.recordPlaybackInfoSourceTitles(playbackBody, r.StandardSTRMHost)
	if got := r.loadSourceTitle("pickcode:pc001"); got != "三体.S01E01.2160p" {
		t.Fatalf("playbackInfo title = %q, want %q", got, "三体.S01E01.2160p")
	}

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Name":              "科学边界",
			"Type":              "Episode",
			"SeriesName":        "三体",
			"ParentIndexNumber": 1,
			"IndexNumber":       1,
			"MediaSources": []map[string]any{
				{
					"Id":   "ms1",
					"Name": "三体.S01E01.2160p",
					"Path": "http://192.168.10.50:8096/strm/api/302?pickcode=pc001",
				},
			},
		})
	}))
	defer embySrv.Close()

	r.EmbyURL = embySrv.URL
	r.EmbyAPIKey = "test-key"
	r.EmbyUserID = "user-1"

	src := r.fetchEmbyItem115Source(context.Background(), "1001", "", false)
	if src != "pickcode:pc001" {
		t.Fatalf("fetchEmbyItem115Source() = %q, want pickcode:pc001", src)
	}
	// 再次收到 PlaybackInfo 低优先级名称，不应覆盖已有的高优先级 Emby 片名
	r.recordPlaybackInfoSourceTitles(playbackBody, r.StandardSTRMHost)

	items := r.listDirectCacheEntries(now)
	if len(items) != 1 {
		t.Fatalf("len(items) = %d, want 1", len(items))
	}
	if items[0].DisplayName != "三体 S01E01 · 科学边界" {
		t.Fatalf("DisplayName = %q, want %q", items[0].DisplayName, "三体 S01E01 · 科学边界")
	}
	if items[0].FileName != "三体.S01E01.2160p.mkv" {
		t.Fatalf("FileName = %q, want %q", items[0].FileName, "三体.S01E01.2160p.mkv")
	}
}

func TestDirectCacheStorageTitleKeyNormalization(t *testing.T) {
	now := time.Now()
	r := &Redir302{}
	storageSrc := embyStorageCacheValue("阿里盘", "/Movies/沙丘2 (2024)/Dune.2024.4K.mkv")
	r.storeSourceTitle(storageSrc, "沙丘2 (2024)", true)

	cacheKey := storageStreamCacheKey("阿里盘", "/Movies/沙丘2 (2024)/Dune.2024.4K.mkv", "Infuse/8.0")
	r.downloadCache.Store(cacheKey, &downloadURLCacheEntry{
		url:         "https://cdn.example.test/download?id=123",
		createdAt:   now,
		expiresAt:   now.Add(time.Hour),
		driverName:  "阿里盘",
		driverType:  "alipan",
		accountName: "阿里盘",
	})

	items := r.listDirectCacheEntries(now)
	if len(items) != 1 {
		t.Fatalf("len(items) = %d, want 1", len(items))
	}
	if items[0].DisplayName != "沙丘2 (2024)" {
		t.Fatalf("DisplayName = %q, want %q", items[0].DisplayName, "沙丘2 (2024)")
	}
	if items[0].FileName != "Dune.2024.4K.mkv" {
		t.Fatalf("FileName = %q, want %q", items[0].FileName, "Dune.2024.4K.mkv")
	}
}
