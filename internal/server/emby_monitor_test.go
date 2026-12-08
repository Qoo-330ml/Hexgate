package server

import (
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/embymonitor"
	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestRewriteEmbyMonitorPosterURLsUsesHexgateProxy(t *testing.T) {
	cfg := &gcfg.Config{
		Emby: gcfg.EmbyConfig{URL: "http://192.168.1.50:8096"},
	}
	sessions := []embymonitor.SessionState{{
		PosterURL: "http://192.168.1.50:8096/Items/series-1/Images/Primary?api_key=secret",
	}}

	rewriteEmbyMonitorPosterURLs(cfg, sessions)

	if got, want := sessions[0].PosterURL, "/api/emby/monitor/poster/series-1"; got != want {
		t.Fatalf("PosterURL = %q, want %q", got, want)
	}
}

func TestRewriteEmbyMonitorPosterURLsLeavesOtherHosts(t *testing.T) {
	cfg := &gcfg.Config{
		Emby: gcfg.EmbyConfig{URL: "http://192.168.1.50:8096"},
	}
	sessions := []embymonitor.SessionState{{
		PosterURL: "https://cdn.example.com/poster.jpg",
	}}

	rewriteEmbyMonitorPosterURLs(cfg, sessions)

	if got, want := sessions[0].PosterURL, "https://cdn.example.com/poster.jpg"; got != want {
		t.Fatalf("PosterURL = %q, want %q", got, want)
	}
}

func TestParsePlaybackLogAccountName(t *testing.T) {
	fields := parseStructuredLogFields("播放 (Emby direct) | 来源=/video/movie.mkv | 客户端=127.0.0.1 | 115账号=guest-a")

	if got, want := firstNonEmpty(fields["115账号"], fields["驱动"]), "guest-a"; got != want {
		t.Fatalf("account = %q, want %q", got, want)
	}
}
