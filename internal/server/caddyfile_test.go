package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
