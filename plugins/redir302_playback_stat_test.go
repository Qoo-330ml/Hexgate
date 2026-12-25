package plugins

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestShouldRecordDirectPlaybackStat(t *testing.T) {
	reqGet := httptest.NewRequest(http.MethodGet, "http://example.com/emby/videos/42/stream", nil)
	reqGet.Header.Set("User-Agent", "Infuse/8.0")
	if !shouldRecordDirectPlaybackStat(reqGet) {
		t.Fatal("normal player GET request should be recorded")
	}

	reqRange := httptest.NewRequest(http.MethodGet, "http://example.com/emby/videos/42/stream", nil)
	reqRange.Header.Set("User-Agent", "Infuse/8.0")
	reqRange.Header.Set("Range", "bytes=0-1048575")
	if !shouldRecordDirectPlaybackStat(reqRange) {
		t.Fatal("normal player range request should be recorded")
	}

	reqHead := httptest.NewRequest(http.MethodHead, "http://example.com/emby/videos/42/stream", nil)
	reqHead.Header.Set("User-Agent", "Infuse/8.0")
	if shouldRecordDirectPlaybackStat(reqHead) {
		t.Fatal("HEAD request must not be recorded")
	}

	reqPreheat := httptest.NewRequest(http.MethodGet, "http://example.com/strm/api/302?path=/a.mkv", nil)
	reqPreheat.Header.Set("X-Hexgate-Preheat", "1")
	if shouldRecordDirectPlaybackStat(reqPreheat) {
		t.Fatal("internal preheat request must not be recorded")
	}

	reqZeroRange := httptest.NewRequest(http.MethodGet, "http://example.com/strm/api/302?path=/a.mkv", nil)
	reqZeroRange.Header.Set("User-Agent", "Infuse/8.0")
	reqZeroRange.Header.Set("Range", "bytes=0-0")
	if shouldRecordDirectPlaybackStat(reqZeroRange) {
		t.Fatal("bytes=0-0 probe request must not be recorded")
	}

	reqGoClient := httptest.NewRequest(http.MethodGet, "http://example.com/strm/api/302?path=/a.mkv", nil)
	reqGoClient.Header.Set("User-Agent", "Go-http-client/1.1")
	if shouldRecordDirectPlaybackStat(reqGoClient) {
		t.Fatal("Go-http-client probe request must not be recorded")
	}
}
