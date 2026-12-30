package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func newSelfHealTestConfig(t *testing.T, host string) *gcfg.Config {
	t.Helper()
	cfg := &gcfg.Config{}
	cfg.System.Host = host
	return cfg
}

func writeSTRM(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write strm: %v", err)
	}
	return path
}

func TestCDNSourceFromSTRMFile(t *testing.T) {
	dir := t.TempDir()
	cfg := newSelfHealTestConfig(t, "hexgate.local")

	byPath := writeSTRM(t, dir, "a.strm", "http://hexgate.local:2083/strm/api/302?path=video%2Ftv%2Fep01.mkv")
	if got := cdnsourceFromSTRMFile(byPath, cfg); got != "video/tv/ep01.mkv" {
		t.Fatalf("path source = %q, want video/tv/ep01.mkv", got)
	}

	byPick := writeSTRM(t, dir, "b.strm", "http://hexgate.local:2083/strm/api/302?pickcode=abc123")
	if got := cdnsourceFromSTRMFile(byPick, cfg); got != "pickcode:abc123" {
		t.Fatalf("pickcode source = %q, want pickcode:abc123", got)
	}

	// 非标准 host（例如别的 Hexgate 实例）不参与自愈，避免误删他人缓存。
	otherHost := writeSTRM(t, dir, "c.strm", "http://other.local:2083/strm/api/302?path=video%2Ftv%2Fep01.mkv")
	if got := cdnsourceFromSTRMFile(otherHost, cfg); got != "" {
		t.Fatalf("foreign host source = %q, want empty", got)
	}

	multi := writeSTRM(t, dir, "d.strm", "http://hexgate.local:2083/strm/api/302?path=a\nhttp://hexgate.local:2083/strm/api/302?path=b")
	if got := cdnsourceFromSTRMFile(multi, cfg); got != "" {
		t.Fatalf("multiline source = %q, want empty", got)
	}

	missing := filepath.Join(dir, "missing.strm")
	if got := cdnsourceFromSTRMFile(missing, cfg); got != "" {
		t.Fatalf("missing file source = %q, want empty", got)
	}
}

func TestClaimCDNSelfHealThrottles(t *testing.T) {
	source := "video/tv/throttle-" + t.Name()
	if !claimCDNSelfHeal(source) {
		t.Fatal("first claim should succeed")
	}
	if claimCDNSelfHeal(source) {
		t.Fatal("second claim within throttle window should be rejected")
	}
	// 不同源互不影响。
	if !claimCDNSelfHeal(source + "-other") {
		t.Fatal("claim for another source should succeed")
	}
}

func TestMaybeSelfHealCDNCacheOnPlaybackStop(t *testing.T) {
	prevDispatch := dispatchCDNSelfHealInvalidate
	var dispatched []string
	var dispatchedPorts []int
	dispatchCDNSelfHealInvalidate = func(source string, port int) {
		dispatched = append(dispatched, source)
		dispatchedPorts = append(dispatchedPorts, port)
	}
	t.Cleanup(func() {
		dispatchCDNSelfHealInvalidate = prevDispatch
		cdnSelfHealCache.Delete("video/tv/ep02.mkv")
	})

	dir := t.TempDir()
	cfg := newSelfHealTestConfig(t, "hexgate.local")
	cfg.Emby.EmbyStrmPath = dir
	cfg.Emby.HexgateStrmPath = dir

	strmPath := writeSTRM(t, dir, "show/ep02.strm", "http://hexgate.local:2083/strm/api/302?path=video%2Ftv%2Fep02.mkv")

	// 播放了 30 秒后停止：属于正常行为，不应触发失效。
	cfg.Emby.DeleteSyncEnabled = true
	played := map[string]any{
		"Path":                  strmPath,
		"PlaybackPositionTicks": int64(30 * 10_000_000),
		"RunTimeTicks":          int64(45 * 60 * 10_000_000),
	}
	maybeSelfHealCDNCacheOnPlaybackStop(cfg, "playback.stop", played)
	if _, ok := cdnSelfHealCache.Load("video/tv/ep02.mkv"); ok {
		t.Fatal("normal stop should not invalidate CDN cache")
	}
	if len(dispatched) != 0 {
		t.Fatalf("normal stop dispatched %v, want none", dispatched)
	}

	// 停在 0 秒：判定为开播失败，应触发一次失效（通过 stub 验证入参，不真的发 HTTP）。
	stalled := map[string]any{
		"Path":                  strmPath,
		"PlaybackPositionTicks": int64(0),
		"RunTimeTicks":          int64(45 * 60 * 10_000_000),
	}
	maybeSelfHealCDNCacheOnPlaybackStop(cfg, "playback.stop", stalled)
	if _, ok := cdnSelfHealCache.Load("video/tv/ep02.mkv"); !ok {
		t.Fatal("stalled playback should invalidate CDN cache")
	}
	if len(dispatched) != 1 || dispatched[0] != "video/tv/ep02.mkv" {
		t.Fatalf("dispatched = %v, want [video/tv/ep02.mkv]", dispatched)
	}
	if wantPort := cfg.EffectivePlaybackPort(); dispatchedPorts[0] != wantPort {
		t.Fatalf("dispatched port = %d, want %d", dispatchedPorts[0], wantPort)
	}

	// 非 stop 事件不处理。
	maybeSelfHealCDNCacheOnPlaybackStop(cfg, "playback.start", stalled)
	if len(dispatched) != 1 {
		t.Fatalf("non-stop event dispatched %v, want single call", dispatched)
	}
}
