package plugins

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/mediasegments"
)

func TestEmbySourceCachePerMediaSourceID(t *testing.T) {
	r := &Redir302{}
	r.rememberEmbySourceForMediaSource("item-42", "ms-4k", "/Movies/Dune.4K.mkv")
	r.rememberEmbySourceForMediaSource("item-42", "ms-1080p", "/Movies/Dune.1080p.mkv")
	r.rememberEmbySource("item-42", "/Movies/Dune.Default.mkv")

	if got := r.lookupFreshEmbySourceForMediaSource("item-42", "ms-4k"); got != "/Movies/Dune.4K.mkv" {
		t.Fatalf("ms-4k got %q, want /Movies/Dune.4K.mkv", got)
	}
	if got := r.lookupFreshEmbySourceForMediaSource("item-42", "ms-1080p"); got != "/Movies/Dune.1080p.mkv" {
		t.Fatalf("ms-1080p got %q, want /Movies/Dune.1080p.mkv", got)
	}
	if got := r.lookupFreshEmbySourceForMediaSource("item-42", ""); got != "/Movies/Dune.Default.mkv" {
		t.Fatalf("empty mediaSourceID got %q, want /Movies/Dune.Default.mkv", got)
	}
	if got := r.lookupFreshEmbySourceForMediaSource("item-42", "ms-missing"); got != "" {
		t.Fatalf("missing mediaSourceID should not hit default cache, got %q", got)
	}
}

func TestConfigReloadThrottled(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("emby:\n  url: http://127.0.0.1:8096\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	r := &Redir302{ConfigFile: cfgPath, configCheckInterval: defaultConfigCheckInterval}
	r.loadConfigFromFile(true)
	firstCheck := r.configLastCheckNano.Load()
	if firstCheck == 0 {
		t.Fatalf("expected configLastCheckNano to be populated after force load")
	}

	// Immediate non-forced call must hit the atomic fast path without re-stating.
	r.loadConfigFromFile(false)
	if secondCheck := r.configLastCheckNano.Load(); secondCheck != firstCheck {
		t.Fatalf("expected throttled loadConfigFromFile(false) not to update configLastCheckNano: %d != %d", secondCheck, firstCheck)
	}
}

func TestPlaybackInfoSinglePassRewrite(t *testing.T) {
	body := []byte(`{
		"MediaSources": [
			{
				"Id": "ms-1",
				"Name": "4K HDR",
				"Path": "http://strm.local/strm/api/302?pickcode=abc1234567890",
				"Protocol": "Http",
				"SupportsDirectPlay": false,
				"SupportsDirectStream": true,
				"SupportsTranscoding": true,
				"MediaStreams": [
					{"Type": "Video", "Codec": "hevc", "Width": 3840, "Height": 2160},
					{"Type": "Audio", "Codec": "truehd", "Channels": 8}
				]
			},
			{
				"Id": "ms-2",
				"Name": "1080p SDR",
				"Path": "http://strm.local/strm/api/302?path=%2FMovies%2FTest.1080p.mkv",
				"Protocol": "Http",
				"MediaStreams": []
			}
		],
		"PlaySessionId": "sess-1"
	}`)

	doc, ok := parsePlaybackInfoDoc(body)
	if !ok {
		t.Fatalf("parsePlaybackInfoDoc failed")
	}

	if got := doc.extract115Source("strm.local", "ms-1"); got != embyPickCodeCacheValue("abc1234567890") {
		t.Fatalf("ms-1 source = %q", got)
	}
	if got := doc.extract115Source("strm.local", "ms-2"); got != "/Movies/Test.1080p.mkv" {
		t.Fatalf("ms-2 source = %q", got)
	}

	r := &Redir302{}
	doc.recordSourceTitlesAndMediaSources(r, "item-99", "strm.local")
	if got := r.lookupFreshEmbySourceForMediaSource("item-99", "ms-1"); got != embyPickCodeCacheValue("abc1234567890") {
		t.Fatalf("recorded ms-1 = %q", got)
	}
	if got := r.lookupFreshEmbySourceForMediaSource("item-99", "ms-2"); got != "/Movies/Test.1080p.mkv" {
		t.Fatalf("recorded ms-2 = %q", got)
	}

	directURL := "https://cdn.115.example/video.mkv?t=9999999999"
	if !doc.rewriteSTRMURLsToDirectURL("strm.local", embyPickCodeCacheValue("abc1234567890"), directURL) {
		t.Fatalf("expected rewriteSTRMURLsToDirectURL to match ms-1")
	}
	req := httptest.NewRequest(http.MethodGet, "https://strm.local/emby/Items/item-99/PlaybackInfo", nil)
	if !doc.rewriteSTRMURLsWithScheme(r, req, "strm.local", func(u string) string { return u + "&sig=ok" }) {
		t.Fatalf("expected rewriteSTRMURLsWithScheme to rewrite ms-2")
	}

	out, changed := doc.marshal(body)
	if !changed {
		t.Fatalf("expected doc.marshal to report changed")
	}
	var parsed struct {
		PlaySessionId string `json:"PlaySessionId"`
		MediaSources  []struct {
			ID   string `json:"Id"`
			Path string `json:"Path"`
		} `json:"MediaSources"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal rewritten body: %v", err)
	}
	if parsed.PlaySessionId != "sess-1" || len(parsed.MediaSources) != 2 {
		t.Fatalf("unexpected rewritten doc: %+v", parsed)
	}
	if parsed.MediaSources[0].Path != directURL {
		t.Fatalf("ms-1 path = %q, want %q", parsed.MediaSources[0].Path, directURL)
	}
	if !strings.HasPrefix(parsed.MediaSources[1].Path, "https://strm.local/strm/api/302?") || !strings.Contains(parsed.MediaSources[1].Path, "&sig=ok") {
		t.Fatalf("ms-2 path = %q", parsed.MediaSources[1].Path)
	}
}

func TestDetailPreheatHasWarmDirectCache(t *testing.T) {
	r := &Redir302{}
	exp := time.Now().Add(10 * time.Minute)

	// 1) Personal/bound 115 user pickcode cache entry includes "|uk=".
	pcKey := pickCodeDownloadCacheKey("pc999", "Infuse/8") + "|uk=u_hash_1"
	r.downloadCache.Store(pcKey, &downloadURLCacheEntry{url: "https://cdn.example/1.mkv", expiresAt: exp})
	if !r.hasWarmDirectCacheForSource(embyPickCodeCacheValue("pc999"), "1.2.3.4", "u_hash_1", "Infuse/8") {
		t.Fatalf("expected warm cache hit for pickcode with userKey")
	}
	if r.hasWarmDirectCacheForSource(embyPickCodeCacheValue("pc999"), "1.2.3.4", "u_other", "Infuse/8") {
		t.Fatalf("expected cache miss for different userKey")
	}

	// 2) Custom storage backend cache entry uses storageStreamCacheKey.
	stVal := embyStorageCacheValue("OpenList主库", "/Movies/Test.mkv")
	stKey := storageStreamCacheKey("OpenList主库", "/Movies/Test.mkv", "Infuse/8")
	r.downloadCache.Store(stKey, &downloadURLCacheEntry{url: "https://ol.example/d/Test.mkv", expiresAt: exp})
	if !r.hasWarmDirectCacheForSource(stVal, "1.2.3.4", "", "Infuse/8") {
		t.Fatalf("expected warm cache hit for custom storage source")
	}
}

func TestCleanMemoryCachesEvictsAuxiliaryMaps(t *testing.T) {
	r := &Redir302{}
	past := time.Now().Add(-10 * time.Minute)
	future := time.Now().Add(10 * time.Minute)

	r.embyTokenAuthCache.Store("tok-old", &embyTokenAuthCacheEntry{valid: true, expiresAt: past})
	r.embyTokenAuthCache.Store("tok-new", &embyTokenAuthCacheEntry{valid: true, expiresAt: future})

	r.embySourceCache.Store("src-old", &timedStringEntry{value: "/a.mkv", expiresAt: past})
	r.embySourceCache.Store("src-new", &timedStringEntry{value: "/b.mkv", expiresAt: future})

	r.detailPreheatMissCache.Store("miss-old", &timedStringEntry{value: "1", expiresAt: past})
	r.detailPreheatMissCache.Store("miss-new", &timedStringEntry{value: "1", expiresAt: future})

	r.segmentItemMetaCache.Store("seg-old", segmentMetaCacheEntry{meta: mediasegments.ItemMeta{ItemID: "1"}, expiresAt: past})
	r.segmentItemMetaCache.Store("seg-new", segmentMetaCacheEntry{meta: mediasegments.ItemMeta{ItemID: "2"}, expiresAt: future})

	r.seriesMetaCache.Store("ser-old", seriesProviderCacheEntry{tmdbID: 1, expiresAt: past})
	r.seriesMetaCache.Store("ser-new", seriesProviderCacheEntry{tmdbID: 2, expiresAt: future})

	r.playbackLogCache.Store("log-old", past)
	r.playbackLogCache.Store("log-new", time.Now())

	r.cleanMemoryCaches(time.Now())

	if _, ok := r.embyTokenAuthCache.Load("tok-old"); ok {
		t.Fatalf("expected tok-old evicted")
	}
	if _, ok := r.embyTokenAuthCache.Load("tok-new"); !ok {
		t.Fatalf("expected tok-new kept")
	}
	if _, ok := r.embySourceCache.Load("src-old"); ok {
		t.Fatalf("expected src-old evicted")
	}
	if _, ok := r.embySourceCache.Load("src-new"); !ok {
		t.Fatalf("expected src-new kept")
	}
	if _, ok := r.detailPreheatMissCache.Load("miss-old"); ok {
		t.Fatalf("expected miss-old evicted")
	}
	if _, ok := r.segmentItemMetaCache.Load("seg-old"); ok {
		t.Fatalf("expected seg-old evicted")
	}
	if _, ok := r.seriesMetaCache.Load("ser-old"); ok {
		t.Fatalf("expected ser-old evicted")
	}
	if _, ok := r.playbackLogCache.Load("log-old"); ok {
		t.Fatalf("expected log-old evicted")
	}
	if _, ok := r.playbackLogCache.Load("log-new"); !ok {
		t.Fatalf("expected log-new kept")
	}
}

func BenchmarkLoadConfigFromFile_Throttled(b *testing.B) {
	dir := b.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("emby:\n  url: http://127.0.0.1:8096\n"), 0o600); err != nil {
		b.Fatalf("write config: %v", err)
	}
	r := &Redir302{ConfigFile: cfgPath, configCheckInterval: defaultConfigCheckInterval}
	r.loadConfigFromFile(true)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.loadConfigFromFile(false)
	}
}

func BenchmarkLoadConfigFromFile_Unthrottled(b *testing.B) {
	dir := b.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("emby:\n  url: http://127.0.0.1:8096\n"), 0o600); err != nil {
		b.Fatalf("write config: %v", err)
	}
	r := &Redir302{ConfigFile: cfgPath, configCheckInterval: -1}
	r.loadConfigFromFile(true)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.loadConfigFromFile(false)
	}
}

func BenchmarkEmbySourceCache_MediaSourceID(b *testing.B) {
	r := &Redir302{}
	r.rememberEmbySourceForMediaSource("item-42", "ms-4k-hevc", "/Movies/Dune.4K.mkv")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := r.lookupFreshEmbySourceForMediaSource("item-42", "ms-4k-hevc"); got == "" {
			b.Fatal("expected hit")
		}
	}
}

func BenchmarkRewriteEmbyPlaybackInfo_SinglePass(b *testing.B) {
	body := []byte(`{
		"MediaSources": [
			{
				"Id": "ms-1",
				"Name": "4K HDR",
				"Path": "http://strm.local/strm/api/302?pickcode=abc1234567890",
				"Protocol": "Http",
				"MediaStreams": [
					{"Type": "Video", "Codec": "hevc", "Width": 3840, "Height": 2160},
					{"Type": "Audio", "Codec": "truehd", "Channels": 8},
					{"Type": "Subtitle", "Codec": "subrip", "Language": "chi"}
				]
			},
			{
				"Id": "ms-2",
				"Name": "1080p SDR",
				"Path": "http://strm.local/strm/api/302?path=%2FMovies%2FTest.1080p.mkv",
				"Protocol": "Http",
				"MediaStreams": [
					{"Type": "Video", "Codec": "h264", "Width": 1920, "Height": 1080}
				]
			}
		],
		"PlaySessionId": "sess-bench-1"
	}`)
	r := &Redir302{}
	req := httptest.NewRequest(http.MethodGet, "https://strm.local/emby/Items/item-99/PlaybackInfo", nil)
	directURL := "https://cdn.115.example/video.mkv?t=9999999999"
	pcSource := embyPickCodeCacheValue("abc1234567890")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doc, ok := parsePlaybackInfoDoc(body)
		if !ok {
			b.Fatal("parse failed")
		}
		_ = doc.extract115Source("strm.local", "ms-1")
		doc.recordSourceTitlesAndMediaSources(r, "item-99", "strm.local")
		doc.rewriteSTRMURLsToDirectURL("strm.local", pcSource, directURL)
		doc.rewriteSTRMURLsWithScheme(r, req, "strm.local", func(u string) string { return u + "&sig=ok" })
		out, changed := doc.marshal(body)
		if !changed || len(out) == 0 {
			b.Fatal("marshal failed")
		}
	}
}
