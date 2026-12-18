package server

import (
	"bytes"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/subscription"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestOfflineTaskMatchesNormalizedMagnetInfoHash(t *testing.T) {
	hash := "8f6a95db64ac7d8b5f8351a5f1eea720308aa8a2"
	fullMagnet := "magnet:?xt=urn:btih:8F6A95DB64AC7D8B5F8351A5F1EEA720308AA8A2&dn=%5BGM-Team%5D+Demo&tr=http%3A%2F%2Ftracker.example%2Fannounce"
	stripped115URL := "magnet:?xt=urn:btih:" + hash

	// 115 strips &dn= / &tr= from task_lists[].url; matching must still succeed via info_hash.
	if !offlineTaskMatches("offline-12345", fullMagnet, hash, stripped115URL) {
		t.Fatalf("expected full magnet with trackers to match 115 stripped task by info_hash")
	}
	// Matching via returned taskID = info_hash even when rawURL differs.
	if !offlineTaskMatches(hash, "", hash, "") {
		t.Fatalf("expected taskID info_hash to match task info_hash")
	}
	// Base32 BTIH magnet should match lowercase hex info_hash from 115.
	rawHashBytes, _ := hex.DecodeString("0123456789abcdef0123456789abcdef01234567")
	b32Hash := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(rawHashBytes)
	if !offlineTaskMatches("", "magnet:?xt=urn:btih:"+b32Hash+"&dn=demo", "0123456789abcdef0123456789abcdef01234567", "") {
		t.Fatalf("expected base32 magnet (%s) to match hex info_hash", b32Hash)
	}
	// Non-matching info_hash must not match.
	if offlineTaskMatches(hash, fullMagnet, "0000000000000000000000000000000000000000", "magnet:?xt=urn:btih:0000000000000000000000000000000000000000") {
		t.Fatalf("different info_hash must not match")
	}
	// ED2K exact URL match still works.
	ed2k := "ed2k://|file|Demo.mkv|12345|ABCDEF|/"
	if !offlineTaskMatches("offline-99", ed2k, "", ed2k) {
		t.Fatalf("expected ed2k exact URL match")
	}
	// Empty taskID and rawURL must never falsely match an arbitrary task.
	if offlineTaskMatches("", "", hash, stripped115URL) {
		t.Fatalf("empty taskID and rawURL must not match arbitrary tasks")
	}
}

func TestFirstReturnedOfflineHashAndExistedError(t *testing.T) {
	respStrings := &vfsplugin.ActionResponse{
		OK:   true,
		Data: map[string]any{"hashes": []string{"0123456789ABCDEF0123456789ABCDEF01234567"}},
	}
	if got := firstReturnedOfflineHash(respStrings); got != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("unexpected hash from []string: %q", got)
	}

	respAny := &vfsplugin.ActionResponse{
		OK:   true,
		Data: map[string]any{"hashes": []any{"", "fedcba9876543210fedcba9876543210fedcba98"}},
	}
	if got := firstReturnedOfflineHash(respAny); got != "fedcba9876543210fedcba9876543210fedcba98" {
		t.Fatalf("unexpected hash from []any: %q", got)
	}

	if !isOfflineTaskExistedError(errors.New("offline download add: offline task existed")) {
		t.Fatal("expected ErrOfflineTaskExisted string to match")
	}
	if !isOfflineTaskExistedError(errors.New(`{"state":false,"errcode":10008,"error_msg":"任务已经存在"}`)) {
		t.Fatal("expected errcode 10008 JSON string to match")
	}
	if isOfflineTaskExistedError(errors.New("offline download add: invalid download link")) {
		t.Fatal("invalid download link must not match existed error")
	}
}

func TestSourceSearchPublicAnimeTorrentAllowsCloudOfflineButPTBlocked(t *testing.T) {
	cfg := &gcfg.Config{}
	cfg.Cookies.MainCookies = []gcfg.CookieEntry{
		{Name: "主号115", Enabled: true, Cookie: "UID=1_A1_1;CID=c;SEID=s"},
	}

	free := 0.0
	srcStub := &stubSearchSourceCatalog{
		sources: []subscription.SourceInstanceDescriptor{
			{ID: "anime-mikan", Name: "蜜柑计划", PluginType: "anime", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch}},
			{ID: "anime-custom", Name: "自定义动漫", PluginType: "anime", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch}},
			{ID: "pt-mteam", Name: "M-Team", PluginType: "pt", Capabilities: []vfsplugin.Capability{vfsplugin.CapSourceSearch}},
		},
		results: map[string]*vfsplugin.SourceItemsResponse{
			"anime-mikan": {
				Items: []vfsplugin.SourceItem{{
					ExternalID:     "mikan-1",
					SourceKind:     "torrent",
					Provider:       "mikan",
					Category:       "anime",
					Title:          "[LoliHouse] 遮天 - 194 [WebRip 1080p HEVC-10bit AAC]",
					DownloadURL:    "https://mikanani.me/Download/20261216/0123456789abcdef0123456789abcdef01234567.torrent",
					InfoHash:       "0123456789abcdef0123456789abcdef01234567",
					DownloadFactor: &free,
				}},
			},
			"anime-custom": {
				Items: []vfsplugin.SourceItem{{
					ExternalID:     "custom-1",
					SourceKind:     "torrent",
					Provider:       "my-custom-label",
					Category:       "anime",
					Title:          "[CustomSub] 遮天 - 195 [WebRip 1080p HEVC-10bit AAC]",
					DownloadURL:    "https://custom.example.test/195.torrent",
					InfoHash:       "1111222233334444555566667777888899990000",
					DownloadFactor: &free,
				}},
			},
			"pt-mteam": {
				Items: []vfsplugin.SourceItem{{
					ExternalID:     "pt-1",
					SourceKind:     "torrent",
					Provider:       "mteam",
					Category:       "tv",
					Title:          "遮天 S01E194 2160p WEB-DL-PTGroup",
					DownloadURL:    "https://pt.example.com/download.php?id=1&passkey=SECRET",
					InfoHash:       "fedcba9876543210fedcba9876543210fedcba98",
					DownloadFactor: &free,
				}},
			},
		},
		lastReq: map[string]vfsplugin.SourceSearchRequest{},
	}

	delStub := &stubSearchDelivery{
		offlineSupport: map[string]bool{"主号115": true},
	}
	deps := &sourceSearchDeps{
		cfg:      cfg,
		sources:  srcStub,
		delivery: delStub,
	}

	r := newSourceSearchTestRouter(t, deps)

	// 1. Search exposes cloud_offline for Mikan & custom-label anime torrents, NOT for PT torrent.
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sources/search", bytes.NewBufferString(`{"query":"遮天"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", rec.Code, rec.Body.String())
	}
	var searchResp struct {
		Items []activeSearchResultItem `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &searchResp); err != nil {
		t.Fatalf("unmarshal search resp: %v", err)
	}
	var mikanItem, customAnimeItem, ptItem *activeSearchResultItem
	for i := range searchResp.Items {
		it := &searchResp.Items[i]
		switch it.SourceInstanceID {
		case "anime-mikan":
			mikanItem = it
		case "anime-custom":
			customAnimeItem = it
		case "pt-mteam":
			ptItem = it
		}
	}
	if mikanItem == nil || customAnimeItem == nil || ptItem == nil {
		t.Fatalf("expected mikan, custom anime and pt items, got %+v", searchResp.Items)
	}
	hasAction := func(actions []string, want string) bool {
		for _, a := range actions {
			if a == want {
				return true
			}
		}
		return false
	}
	if !hasAction(mikanItem.Actions, "cloud_offline") {
		t.Fatalf("expected Mikan torrent with InfoHash to expose cloud_offline action, got %v", mikanItem.Actions)
	}
	if !hasAction(customAnimeItem.Actions, "cloud_offline") {
		t.Fatalf("expected custom-label anime torrent with InfoHash to expose cloud_offline action, got %v", customAnimeItem.Actions)
	}
	if hasAction(ptItem.Actions, "cloud_offline") {
		t.Fatalf("PT torrent must NOT expose cloud_offline action, got %v", ptItem.Actions)
	}

	// 2. Dispatching cloud_offline on custom-label anime torrent works even when client omits plugin_type.
	customPayload := *customAnimeItem
	customPayload.PluginType = ""
	dispatchBody, _ := json.Marshal(map[string]any{
		"action":     "cloud_offline",
		"storage_id": "主号115",
		"item":       customPayload,
	})
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/api/sources/dispatch", bytes.NewReader(dispatchBody)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected custom anime cloud_offline dispatch 200, got %d: %s", rec2.Code, rec2.Body.String())
	}
	wantMagnet := "magnet:?xt=urn:btih:1111222233334444555566667777888899990000"
	if delStub.lastOffline == nil || delStub.lastOffline.URL != wantMagnet {
		t.Fatalf("expected synthesized magnet %q, got %+v", wantMagnet, delStub.lastOffline)
	}

	// 3. Direct cloud_offline dispatch on PT torrent must be rejected (HTTP 400) without triggering lazy payload unlock.
	delStub.lastOffline = nil
	ptDispatchBody, _ := json.Marshal(map[string]any{
		"action":     "cloud_offline",
		"storage_id": "主号115",
		"item":       ptItem,
	})
	rec3 := httptest.NewRecorder()
	r.ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/api/sources/dispatch", bytes.NewReader(ptDispatchBody)))
	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("expected PT torrent cloud_offline dispatch 400, got %d: %s", rec3.Code, rec3.Body.String())
	}
	if delStub.lastOffline != nil {
		t.Fatalf("PT torrent must never reach SubmitCloudOffline, got %+v", delStub.lastOffline)
	}

	// 4. Spoofing plugin_type="anime", provider="mikan", source_kind="" on a PT item with payload_token must STILL be blocked.
	spoofedPT := *ptItem
	spoofedPT.PluginType = "anime"
	spoofedPT.Provider = "mikan"
	spoofedPT.SourceKind = ""
	spoofBody, _ := json.Marshal(map[string]any{
		"action":     "cloud_offline",
		"storage_id": "主号115",
		"item":       spoofedPT,
	})
	rec4 := httptest.NewRecorder()
	r.ServeHTTP(rec4, httptest.NewRequest(http.MethodPost, "/api/sources/dispatch", bytes.NewReader(spoofBody)))
	if rec4.Code != http.StatusBadRequest {
		t.Fatalf("expected spoofed PT cloud_offline dispatch 400, got %d: %s", rec4.Code, rec4.Body.String())
	}
	if delStub.lastOffline != nil {
		t.Fatalf("spoofed PT item must never leak passkey or reach SubmitCloudOffline, got %+v", delStub.lastOffline)
	}
}
