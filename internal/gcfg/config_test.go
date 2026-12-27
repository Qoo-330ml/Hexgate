package gcfg

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestUpdateSerializesReadModifyWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := Save(path, &Config{}); err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, update := range []func(*Config){
		func(cfg *Config) { cfg.Admin.User = "admin" },
		func(cfg *Config) { cfg.System.Host = "example.test" },
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := Update(path, func(cfg *Config) error { update(cfg); return nil }); err != nil {
				t.Errorf("Update() error = %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Admin.User != "admin" || cfg.System.Host != "example.test" {
		t.Fatalf("concurrent updates were lost: %#v", cfg)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config mode = %o, want 600", info.Mode().Perm())
	}
}

func TestNotificationDefaultNamesUseGenericLabels(t *testing.T) {
	cfg := &Config{
		Notification: NotificationConfig{
			Barks: []BarkNotificationConfig{
				{},
				{},
			},
			Webhooks: []WebhookNotificationConfig{
				{},
			},
			ServerChans: []ServerChanNotificationConfig{
				{},
			},
			WeChatWorkApps: []WeChatWorkAppNotificationConfig{
				{},
			},
		},
	}

	cfg.applyDefaults()

	if got := cfg.Notification.Barks[0].Name; got != "通知 #1" {
		t.Fatalf("first bark name = %q, want 通知 #1", got)
	}
	if got := cfg.Notification.Barks[1].Name; got != "通知 #2" {
		t.Fatalf("second bark name = %q, want 通知 #2", got)
	}
	if got := cfg.Notification.Webhooks[0].Name; got != "通知 #3" {
		t.Fatalf("webhook name = %q, want 通知 #3", got)
	}
	if got := cfg.Notification.ServerChans[0].Name; got != "通知 #4" {
		t.Fatalf("serverchan name = %q, want 通知 #4", got)
	}
	if got := cfg.Notification.WeChatWorkApps[0].Name; got != "通知 #5" {
		t.Fatalf("wechat work app name = %q, want 通知 #5", got)
	}
}

func TestEmbyPathMappingDefaultsToDockerStrmRoot(t *testing.T) {
	cfg := &Config{}

	cfg.applyDefaults()

	if got := cfg.Emby.HexgateStrmPath; got != "/strm" {
		t.Fatalf("HexgateStrmPath = %q, want /strm", got)
	}
	if got := cfg.Emby.EmbyStrmPath; got != "/strm" {
		t.Fatalf("EmbyStrmPath = %q, want /strm", got)
	}
}

func TestAdditionalEmbyServersLoadFromYAML(t *testing.T) {
	var cfg Config
	if err := yaml.Unmarshal([]byte(`
emby:
  url: http://main.example
  api_key: main-key
  additional_servers:
    - name: 副 Emby
      enabled: true
      url: http://extra.example
      api_key: extra-key
      port: 2077
`), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.applyDefaults()

	if len(cfg.Emby.AdditionalServers) != 1 {
		t.Fatalf("AdditionalServers len = %d, want 1", len(cfg.Emby.AdditionalServers))
	}
	server := cfg.Emby.AdditionalServers[0]
	if !server.Enabled || server.Name != "副 Emby" || server.URL != "http://extra.example" || server.APIKey != "extra-key" || server.Port != 2077 {
		t.Fatalf("AdditionalServers[0] = %#v", server)
	}
}

func TestStrmTaskRedirectPortDefaultsAndHost(t *testing.T) {
	cfg := &Config{
		System: SystemConfig{Host: "192.168.1.10"},
		Strm: StrmConfig{Tasks: []StrmTask{
			{Name: "主库"},
			{Name: "副库", RedirectPort: 2077},
		}},
	}

	cfg.applyDefaults()

	if got := cfg.Strm.Tasks[0].RedirectPort; got != 0 {
		t.Fatalf("default RedirectPort = %d, want 0 (follow playback_port)", got)
	}
	if got := cfg.EffectiveStrmTaskRedirectPort(cfg.Strm.Tasks[0]); got != 2083 {
		t.Fatalf("EffectiveStrmTaskRedirectPort = %d, want 2083", got)
	}
	if got := cfg.Strm.Tasks[1].RedirectPort; got != 2077 {
		t.Fatalf("custom RedirectPort = %d, want 2077", got)
	}
	if got := cfg.RedirectHostForPort(cfg.Strm.Tasks[1].RedirectPort); got != "http://192.168.1.10:2077" {
		t.Fatalf("RedirectHostForPort = %q", got)
	}

	// Custom system.playback_port is followed automatically when task.RedirectPort == 0
	cfg.System.PlaybackPort = 9083
	if got := cfg.EffectivePlaybackPort(); got != 9083 {
		t.Fatalf("EffectivePlaybackPort = %d, want 9083", got)
	}
	if got := cfg.EffectiveStrmTaskRedirectPort(cfg.Strm.Tasks[0]); got != 9083 {
		t.Fatalf("EffectiveStrmTaskRedirectPort with custom playback_port = %d, want 9083", got)
	}
	if got := cfg.RedirectHostForPort(cfg.Strm.Tasks[0].RedirectPort); got != "http://192.168.1.10:9083" {
		t.Fatalf("RedirectHostForPort(0) = %q, want http://192.168.1.10:9083", got)
	}
	if got := cfg.RedirectHostForPort(cfg.Strm.Tasks[1].RedirectPort); got != "http://192.168.1.10:2077" {
		t.Fatalf("RedirectHostForPort(2077) = %q, want http://192.168.1.10:2077", got)
	}
}

func TestEmbyMonitorDefaults(t *testing.T) {
	cfg := &Config{}

	cfg.applyDefaults()

	if cfg.EmbyMonitor.CheckIntervalSeconds != 10 {
		t.Fatalf("CheckIntervalSeconds = %d, want 10", cfg.EmbyMonitor.CheckIntervalSeconds)
	}
	if cfg.EmbyMonitor.AlertThreshold != 2 {
		t.Fatalf("AlertThreshold = %d, want 2", cfg.EmbyMonitor.AlertThreshold)
	}
	if cfg.EmbyMonitor.RiskAction != "disable_user" {
		t.Fatalf("RiskAction = %q, want disable_user", cfg.EmbyMonitor.RiskAction)
	}
	if cfg.EmbyMonitor.IPv6PrefixLength != 64 {
		t.Fatalf("IPv6PrefixLength = %d, want 64", cfg.EmbyMonitor.IPv6PrefixLength)
	}
	if cfg.EmbyMonitor.ConcurrentStream.MaxStreams != 1 {
		t.Fatalf("ConcurrentStream.MaxStreams = %d, want 1", cfg.EmbyMonitor.ConcurrentStream.MaxStreams)
	}
	if cfg.EmbyMonitor.ConcurrentStream.RiskAction != "stop_session" {
		t.Fatalf("ConcurrentStream.RiskAction = %q, want stop_session", cfg.EmbyMonitor.ConcurrentStream.RiskAction)
	}
	if cfg.EmbyMonitor.ConcurrentStream.CooldownSeconds != 60 {
		t.Fatalf("ConcurrentStream.CooldownSeconds = %d, want 60", cfg.EmbyMonitor.ConcurrentStream.CooldownSeconds)
	}
	if cfg.EmbyMonitor.ClientControl.RiskAction != "audit" {
		t.Fatalf("ClientControl.RiskAction = %q, want audit", cfg.EmbyMonitor.ClientControl.RiskAction)
	}
	if cfg.EmbyMonitor.ClientControl.CooldownSeconds != 300 {
		t.Fatalf("ClientControl.CooldownSeconds = %d, want 300", cfg.EmbyMonitor.ClientControl.CooldownSeconds)
	}
	if cfg.IPLocation.TimeoutSeconds != 10 {
		t.Fatalf("IPLocation TimeoutSeconds = %d, want 10", cfg.IPLocation.TimeoutSeconds)
	}
	if cfg.IPLocation.CacheTTLSeconds != 86400 {
		t.Fatalf("IPLocation CacheTTLSeconds = %d, want 86400", cfg.IPLocation.CacheTTLSeconds)
	}
}

func TestCookieTransferDefaults(t *testing.T) {
	cfg := &Config{}

	cfg.applyDefaults()

	if got := cfg.Cookies.TransferMode; got != "on" {
		t.Fatalf("TransferMode = %q, want on", got)
	}
	if got := cfg.Cookies.InstantTransferDir; got != "/Hexgate" {
		t.Fatalf("InstantTransferDir = %q, want /Hexgate", got)
	}
}

func TestCookieTransferModePreservesOn(t *testing.T) {
	cfg := &Config{Cookies: CookiesConfig{TransferMode: "on", InstantTransferDir: "/cache"}}

	cfg.applyDefaults()

	if got := cfg.Cookies.TransferMode; got != "on" {
		t.Fatalf("TransferMode = %q, want on", got)
	}
	if got := cfg.Cookies.InstantTransferDir; got != "/cache" {
		t.Fatalf("InstantTransferDir = %q, want /cache", got)
	}
}

func TestGuestCookieCleanupDefaults(t *testing.T) {
	cfg := &Config{Cookies: CookiesConfig{GuestCookies: []CookieEntry{{Name: "guest"}}}}

	cfg.applyDefaults()

	entry := cfg.Cookies.GuestCookies[0]
	if entry.GuestCleanupEnabled {
		t.Fatal("GuestCleanupEnabled = true, want false")
	}
	if entry.GuestCleanupLow != 70 || entry.GuestCleanupHigh != 90 {
		t.Fatalf("guest cleanup range = %d-%d, want 70-90", entry.GuestCleanupLow, entry.GuestCleanupHigh)
	}
}

func TestGuestCookieCleanupInvalidRangeUsesDefaults(t *testing.T) {
	cfg := &Config{Cookies: CookiesConfig{GuestCookies: []CookieEntry{{Name: "guest", GuestCleanupLow: 90, GuestCleanupHigh: 80}}}}

	cfg.applyDefaults()

	entry := cfg.Cookies.GuestCookies[0]
	if entry.GuestCleanupLow != 70 || entry.GuestCleanupHigh != 90 {
		t.Fatalf("guest cleanup range = %d-%d, want 70-90", entry.GuestCleanupLow, entry.GuestCleanupHigh)
	}
}

func TestCookieTransferModeSupportsOnAndOff(t *testing.T) {
	for _, mode := range []string{"", "on", "auto", "instant_transfer", "share_transfer", "unexpected"} {
		cfg := &Config{Cookies: CookiesConfig{TransferMode: mode, InstantTransferDir: "/cache"}}

		cfg.applyDefaults()

		if got := cfg.Cookies.TransferMode; got != "on" {
			t.Fatalf("TransferMode(%q) = %q, want on", mode, got)
		}
		if got := cfg.Cookies.InstantTransferDir; got != "/cache" {
			t.Fatalf("InstantTransferDir = %q, want /cache", got)
		}
	}

	offCfg := &Config{Cookies: CookiesConfig{TransferMode: "off", InstantTransferDir: "/cache"}}
	offCfg.applyDefaults()
	if got := offCfg.Cookies.TransferMode; got != "off" {
		t.Fatalf("TransferMode(off) = %q, want off", got)
	}
	if got := offCfg.Cookies.TransferFallbackPolicy; got != TransferFallbackMain {
		t.Fatalf("TransferFallbackPolicy = %q, want %q", got, TransferFallbackMain)
	}
}

func TestNotificationDefaultNames(t *testing.T) {
	cfg := &Config{
		Notification: NotificationConfig{
			Barks:    []BarkNotificationConfig{{Enabled: true, URL: "https://example.test/bark"}},
			Webhooks: []WebhookNotificationConfig{{Enabled: true, URL: "https://example.test/webhook"}},
		},
	}

	cfg.applyDefaults()

	if got := cfg.Notification.Barks[0].Name; got != "通知 #1" {
		t.Fatalf("bark name = %q, want 通知 #1", got)
	}
	if got := cfg.Notification.Webhooks[0].Name; got != "通知 #2" {
		t.Fatalf("webhook name = %q, want 通知 #2", got)
	}
}

func TestCategoryPolicyPreservesYAMLOrder(t *testing.T) {
	var cfg Config
	err := yaml.Unmarshal([]byte(`
movie:
  动画电影:
    genre_ids: "16"
  华语电影:
    original_language: "zh,cn"
  外语电影:
`), &cfg)
	if err != nil {
		t.Fatal(err)
	}

	if len(cfg.Movie) != 3 {
		t.Fatalf("got %d movie rules, want 3", len(cfg.Movie))
	}
	if got := cfg.Movie[0].Name; got != "动画电影" {
		t.Fatalf("first rule = %q, want 动画电影", got)
	}
	if got := cfg.Movie[1].OriginalLanguage; got != "zh,cn" {
		t.Fatalf("second original_language = %q, want zh,cn", got)
	}
}

func TestCategoryPolicyMarshalsAsYAMLMapping(t *testing.T) {
	cfg := Config{
		Movie: CategoryPolicy{
			{Name: "动画电影", GenreIDs: "16"},
			{Name: "外语电影"},
		},
	}

	data, err := yaml.Marshal(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "动画电影:") || !strings.Contains(text, "genre_ids: \"16\"") || !strings.Contains(text, "外语电影: {}") {
		t.Fatalf("unexpected yaml:\n%s", text)
	}
}

func TestGuestCookieModesAreIndependent(t *testing.T) {
	cfg := &Config{Cookies: CookiesConfig{GuestCookies: []CookieEntry{
		{Name: "pool-only", Enabled: true, Cookie: "a", LoadBalanceEnabled: true},
		{Name: "bound-only", Enabled: true, Cookie: "b", BoundEmbyUsers: []BoundEmbyUser{{ID: "u1"}}},
		{Name: "both", Enabled: true, Cookie: "c", LoadBalanceEnabled: true, BoundEmbyUsers: []BoundEmbyUser{{ID: "u2"}}},
	}}}

	pool := cfg.ActiveGuestCookies()
	if len(pool) != 2 || pool[0].Name != "pool-only" || pool[1].Name != "both" {
		t.Fatalf("public pool = %#v", pool)
	}
	bound := cfg.ActivePersonalGuestCookies()
	if len(bound) != 2 || bound[0].Name != "bound-only" || bound[1].Name != "both" {
		t.Fatalf("bound guests = %#v", bound)
	}
}

func TestFindIdleDualDriverByNameAvoidsBusyRequestedCookie(t *testing.T) {
	cfg := &Config{Cookies: CookiesConfig{MainCookies: []CookieEntry{
		{Name: "cookie1", Cookie: "a", Enabled: true},
		{Name: "cookie2", Cookie: "b", Enabled: true},
	}}}

	ref := cfg.FindIdleDualDriverByName("cookie1", func(name string) bool { return name == "cookie1" })
	if ref == nil || ref.Cookie == nil || ref.Cookie.Name != "cookie2" {
		t.Fatalf("ref = %#v, want cookie2", ref)
	}
}

func TestFindIdleDualDriverByNameKeepsRequestedCookieWhenNoIdleAlternative(t *testing.T) {
	cfg := &Config{Cookies: CookiesConfig{MainCookies: []CookieEntry{
		{Name: "cookie1", Cookie: "a", Enabled: true},
	}}}

	ref := cfg.FindIdleDualDriverByName("cookie1", func(name string) bool { return name == "cookie1" })
	if ref == nil || ref.Cookie == nil || ref.Cookie.Name != "cookie1" {
		t.Fatalf("ref = %#v, want cookie1", ref)
	}
}

func TestFindIdleDualDriverByNameAvoidsBusyUnnamedFirstCookie(t *testing.T) {
	cfg := &Config{Cookies: CookiesConfig{MainCookies: []CookieEntry{
		{Cookie: "a", Enabled: true},
		{Cookie: "b", Enabled: true},
	}}}

	ref := cfg.FindIdleDualDriverByName("", func(name string) bool { return name == "admin#1" })
	if ref == nil || ref.Cookie == nil || ref.Cookie.Name != "admin#2" {
		t.Fatalf("ref = %#v, want admin#2", ref)
	}
}

func TestStrmLifeEventsPollIntervalDefaultsAndBounds(t *testing.T) {
	if got := (StrmLifeEventsConfig{}).EffectivePollIntervalSeconds(); got != 1800 {
		t.Fatalf("default EffectivePollIntervalSeconds = %d, want 1800", got)
	}
	if got := (StrmLifeEventsConfig{PollIntervalSeconds: 15}).EffectivePollIntervalSeconds(); got != 60 {
		t.Fatalf("min clamp EffectivePollIntervalSeconds = %d, want 60", got)
	}
	if got := (StrmLifeEventsConfig{PollIntervalSeconds: 100000}).EffectivePollIntervalSeconds(); got != 86400 {
		t.Fatalf("max clamp EffectivePollIntervalSeconds = %d, want 86400", got)
	}
	if got := (StrmLifeEventsConfig{PollIntervalSeconds: 600}).EffectivePollIntervalSeconds(); got != 600 {
		t.Fatalf("custom EffectivePollIntervalSeconds = %d, want 600", got)
	}
}
