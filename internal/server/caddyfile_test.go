package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp"
	_ "github.com/caddyserver/caddy/v2/modules/logging"

	_ "github.com/Qoo-330ml/Hexgate/plugins"
)

func TestEnsureCaddyfileWritesCaddyRuntimeLog(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	outputPath := filepath.Join(dir, "Caddyfile")
	logDir := filepath.Join(dir, "log")

	if err := os.WriteFile(configPath, []byte("emby:\n  url: http://emby.test\n"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureCaddyfile(CaddyfileOptions{
		ConfigPath: configPath,
		OutputPath: outputPath,
		LogDir:     logDir,
	}); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(body)

	if !strings.Contains(content, "admin localhost:2019") {
		t.Fatalf("expected caddy admin bound to localhost:2019, got:\n%s", content)
	}
	if !strings.Contains(content, `output file "`+filepath.Join(logDir, "caddy.log")+`"`) {
		t.Fatalf("expected caddy runtime log output, got:\n%s", content)
	}
	if !strings.Contains(content, `output file "`+filepath.Join(logDir, "access.log")+`"`) {
		t.Fatalf("expected access log output, got:\n%s", content)
	}
	for _, want := range []string{"roll_size 20mb", "roll_keep 5", "format console", "time_format wall", "time_local"} {
		if !strings.Contains(content, want) {
			t.Fatalf("expected readable rolling caddy log directive %q, got:\n%s", want, content)
		}
	}
	if strings.Contains(content, "coplay_copy_allowed") {
		t.Fatalf("did not expect legacy coplay_copy_allowed directive, got:\n%s", content)
	}
	if strings.Contains(content, "trusted_proxies") {
		t.Fatalf("did not expect trusted_proxies when unconfigured, got:\n%s", content)
	}
}

func TestEnsureCaddyfileWritesTrustedProxiesAndParsesWithCaddy(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	outputPath := filepath.Join(dir, "Caddyfile")
	logDir := filepath.Join(dir, "log")

	if err := os.WriteFile(configPath, []byte(`
system:
  trusted_proxies:
    - "192.168.10.6"
    - "private_ranges"
    - "invalid-entry"
emby:
  url: http://emby.test
`), 0644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureCaddyfile(CaddyfileOptions{
		ConfigPath: configPath,
		OutputPath: outputPath,
		LogDir:     logDir,
	}); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(body)

	for _, want := range []string{
		"servers {",
		"trusted_proxies static 192.168.10.6/32 private_ranges",
		"trusted_proxies_strict",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("expected %q in Caddyfile, got:\n%s", want, content)
		}
	}
	if strings.Contains(content, "invalid-entry") {
		t.Fatalf("invalid trusted proxy entry must not be emitted into Caddyfile:\n%s", content)
	}

	adapter := caddyfile.Adapter{ServerType: httpcaddyfile.ServerType{}}
	if _, _, err := adapter.Adapt(body, nil); err != nil {
		t.Fatalf("generated Caddyfile failed Caddy adapter validation: %v\n%s", err, content)
	}
}

func TestEnsureCaddyfileWritesAdditionalEmbyPorts(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	outputPath := filepath.Join(dir, "Caddyfile")
	logDir := filepath.Join(dir, "log")

	if err := os.WriteFile(configPath, []byte(`
emby:
  url: http://main.emby
  api_key: main-key
  additional_servers:
    - name: 客厅
      enabled: true
      url: http://extra-1.emby
      api_key: extra-key-1
    - name: 书房
      enabled: true
      url: http://extra-2.emby
      api_key: extra-key-2
      port: 2082
    - name: 越界
      enabled: true
      url: http://extra-3.emby
      api_key: extra-key-3
      port: 2084
system:
  host: 192.168.1.10
`), 0644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureCaddyfile(CaddyfileOptions{
		ConfigPath: configPath,
		OutputPath: outputPath,
		LogDir:     logDir,
	}); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(body)
	for _, want := range []string{
		":2077",
		":2082",
		"http://extra-1.emby",
		"extra-key-1",
		"http://extra-2.emby",
		"lock_emby_config",
		"access-emby-2077.log",
		"access-emby-2082.log",
		`standard_strm_host "192.168.1.10:2077"`,
		`standard_strm_host "192.168.1.10:2082"`,
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("expected %q in Caddyfile, got:\n%s", want, content)
		}
	}
	if strings.Contains(content, ":2084") || strings.Contains(content, "extra-3.emby") {
		t.Fatalf("out-of-range additional Emby was included:\n%s", content)
	}
}

func TestEnsureCaddyfileCustomPlaybackAndAdditionalPorts(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	outputPath := filepath.Join(dir, "Caddyfile")
	logDir := filepath.Join(dir, "log")

	if err := os.WriteFile(configPath, []byte(`
system:
  host: 192.168.1.10
  playback_port: 9083
emby:
  url: http://main.emby
  api_key: main-key
  additional_servers:
    - name: 任意端口副库
      enabled: true
      url: http://extra-custom.emby
      api_key: extra-key-custom
      port: 19090
    - name: 与主端口冲突
      enabled: true
      url: http://extra-dup.emby
      api_key: extra-key-dup
      port: 9083
`), 0644); err != nil {
		t.Fatal(err)
	}

	if err := EnsureCaddyfile(CaddyfileOptions{
		ConfigPath: configPath,
		OutputPath: outputPath,
		LogDir:     logDir,
	}); err != nil {
		t.Fatal(err)
	}

	body, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(body)
	for _, want := range []string{
		":9083 {",
		":19090 {",
		"http://extra-custom.emby",
		`standard_strm_host "192.168.1.10:19090"`,
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("expected %q in Caddyfile, got:\n%s", want, content)
		}
	}
	if strings.Contains(content, ":2083 {") {
		t.Fatalf("default :2083 should not appear when playback_port is 9083:\n%s", content)
	}
	if strings.Contains(content, "extra-dup.emby") {
		t.Fatalf("conflicting additional Emby port 9083 should be skipped:\n%s", content)
	}
}
