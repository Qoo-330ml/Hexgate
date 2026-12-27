package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

type CaddyfileOptions struct {
	ConfigPath string
	OutputPath string
	LogDir     string
}

func EnsureCaddyfile(opts CaddyfileOptions) error {
	configPath := opts.ConfigPath
	if configPath == "" {
		configPath = configPathDefault
	}
	configAbs, err := filepath.Abs(configPath)
	if err != nil {
		configAbs = configPath
	}
	configDir := filepath.Dir(configAbs)

	outputPath := opts.OutputPath
	if outputPath == "" {
		outputPath = filepath.Join(configDir, "Caddyfile")
	}

	logDir := opts.LogDir
	if logDir == "" {
		logDir = filepath.Join(configDir, "log")
	}

	cfg, _ := gcfg.Load(configAbs)
	serversBlock := caddyfileServersBlock(cfg)
	mainPort := gcfg.DefaultPlaybackPort
	if cfg != nil {
		mainPort = cfg.EffectivePlaybackPort()
	}

	caddyfileContent := fmt.Sprintf(`# 此文件由 hexgate-server 自动创建，一般无需手动修改
# redir302 会通过 config_file 读取 config.yaml，并按 emby.url 反代到 Emby
{
	admin localhost:2019%s
	log {
		output file %s {
			roll_size 20mb
			roll_keep 5
			roll_keep_for 168h
		}
		format console {
			time_format wall
			time_local
		}
		level INFO
	}
}

:%d {
	log {
		output file %s {
			roll_size 20mb
			roll_keep 5
			roll_keep_for 168h
		}
		format console {
			time_format wall
			time_local
		}
	}
	route {
		route /emby/Users/ForgotPassword* {
			respond "垃圾，滚蛋" 403 {
				close
			}
		}
		redir302 {
			config_file %s
		}
	}
}
`, serversBlock, strconv.Quote(filepath.Join(logDir, "caddy.log")), mainPort, strconv.Quote(filepath.Join(logDir, "access.log")), strconv.Quote(configAbs))
	caddyfileContent += additionalEmbyCaddyfileBlocks(cfg, configAbs, logDir, mainPort)

	if err := os.MkdirAll(filepath.Dir(outputPath), 0755); err != nil {
		return fmt.Errorf("create caddyfile directory: %w", err)
	}
	if err := os.WriteFile(outputPath, caddyfile.Format([]byte(caddyfileContent)), 0644); err != nil {
		return fmt.Errorf("write caddyfile: %w", err)
	}
	return nil
}

func caddyfileServersBlock(cfg *gcfg.Config) string {
	if cfg == nil {
		return ""
	}
	args := gcfg.CaddyfileTrustedProxyArgs(cfg.System.TrustedProxies)
	if len(args) == 0 {
		return ""
	}
	return fmt.Sprintf(`
	servers {
		trusted_proxies static %s
		trusted_proxies_strict
	}`, strings.Join(args, " "))
}

const (
	additionalEmbyPortStart = 2077
	additionalEmbyPortEnd   = 2082
	caddyAdminPort          = 2019
)

func effectiveManagementPort() int {
	if p := gcfg.ParsePortFromAddr(os.Getenv("SERVER_PORT")); p > 0 {
		return p
	}
	if serverPort > 0 && serverPort <= 65535 {
		return serverPort
	}
	return 2084
}

func additionalEmbyCaddyfileBlocks(cfg *gcfg.Config, configPath, logDir string, mainPort int) string {
	if cfg == nil {
		return ""
	}
	var b strings.Builder
	mgmtPort := effectiveManagementPort()
	reservedPorts := map[int]bool{
		mainPort:       true,
		mgmtPort:       true,
		caddyAdminPort: true,
	}
	// Pre-reserve valid explicit ports so auto-assigned ports (2077..2082) never collide with them.
	explicitReserved := map[int]bool{}
	for _, srv := range cfg.Emby.AdditionalServers {
		if !srv.Enabled || strings.TrimSpace(srv.URL) == "" || strings.TrimSpace(srv.APIKey) == "" {
			continue
		}
		if srv.Port >= 1 && srv.Port <= 65535 && !reservedPorts[srv.Port] {
			explicitReserved[srv.Port] = true
		}
	}

	nextPort := additionalEmbyPortStart
	usedPorts := map[int]bool{}
	for i, server := range cfg.Emby.AdditionalServers {
		if !server.Enabled || strings.TrimSpace(server.URL) == "" || strings.TrimSpace(server.APIKey) == "" {
			continue
		}
		port := server.Port
		if port == 0 {
			for nextPort <= additionalEmbyPortEnd && (reservedPorts[nextPort] || usedPorts[nextPort] || explicitReserved[nextPort]) {
				nextPort++
			}
			if nextPort > additionalEmbyPortEnd {
				continue
			}
			port = nextPort
			nextPort++
		}
		if port < 1 || port > 65535 || reservedPorts[port] || usedPorts[port] {
			continue
		}
		usedPorts[port] = true
		name := strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ").Replace(server.Name))
		if name == "" {
			name = fmt.Sprintf("additional-%d", i+1)
		}
		standardHostLine := ""
		if standardHost := gcfg.StandardSTRMHostForPort(cfg.System.Host, port); standardHost != "" {
			standardHostLine = "\n\t\t\tstandard_strm_host " + strconv.Quote(standardHost)
		}
		fmt.Fprintf(&b, `
# 附加 Emby: %s
:%d {
	log {
		output file %s {
			roll_size 20mb
			roll_keep 5
			roll_keep_for 168h
		}
		format console {
			time_format wall
			time_local
		}
	}
	route {
		route /emby/Users/ForgotPassword* {
			respond "垃圾，滚蛋" 403 {
				close
			}
		}
		redir302 {
			config_file %s
			emby_url %s
			emby_api_key %s
			%s
			lock_emby_config
		}
	}
}
`, name, port, strconv.Quote(filepath.Join(logDir, fmt.Sprintf("access-emby-%d.log", port))), strconv.Quote(configPath), strconv.Quote(strings.TrimSpace(server.URL)), strconv.Quote(strings.TrimSpace(server.APIKey)), strings.TrimPrefix(standardHostLine, "\n\t\t\t"))
	}
	return b.String()
}
