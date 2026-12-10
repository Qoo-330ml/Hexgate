package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin/ptcatalog"
)

var validSiteIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// SiteConfig aliases ptcatalog.SitePreset so sources/pt and Hexgate core share one canonical schema.
type SiteConfig = ptcatalog.SitePreset

// NexusPHPSelectors aliases ptcatalog.Selectors.
type NexusPHPSelectors = ptcatalog.Selectors

func defaultNexusPHPConfig(siteID string) SiteConfig {
	return ptcatalog.DefaultNexusPHPPreset(siteID)
}

func defaultMTeamConfig(siteID string) SiteConfig {
	if preset, ok := ptcatalog.FindBuiltinByID("mteam"); ok {
		if strings.TrimSpace(siteID) != "" {
			preset.ID = strings.ToLower(strings.TrimSpace(siteID))
		}
		return preset
	}
	return SiteConfig{
		ID:       "mteam",
		Name:     "M-Team",
		Driver:   ptcatalog.DriverMTeamAPI,
		AuthType: ptcatalog.AuthAPIKey,
		BaseURL:  "https://kp.m-team.cc",
		APIURL:   "https://api.m-team.cc",
		Timezone: "Asia/Shanghai",
	}
}

func siteConfigDirs(stateDir string) []string {
	var dirs []string
	if sd := strings.TrimSpace(stateDir); sd != "" {
		dirs = append(dirs, filepath.Join(sd, "site-configs"))
	}
	dirs = append(dirs, filepath.Join("data", "site-configs"))
	return dirs
}

// ensureSiteConfigTemplate creates _template.yaml in the writable site-configs directory if absent.
func ensureSiteConfigTemplate(stateDir string) {
	dirs := siteConfigDirs(stateDir)
	if len(dirs) == 0 {
		return
	}
	targetDir := dirs[0]
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return
	}
	tplPath := filepath.Join(targetDir, "_template.yaml")
	if _, err := os.Stat(tplPath); err == nil {
		return
	}
	_ = os.WriteFile(tplPath, []byte(ptcatalog.TemplateYAML()), 0o644)
}

func loadSiteConfig(siteID, driverOverride, stateDir, inlineYAML string) (SiteConfig, error) {
	id := strings.ToLower(strings.TrimSpace(siteID))
	drv := strings.ToLower(strings.TrimSpace(driverOverride))
	if id != "" && !validSiteIDRE.MatchString(id) {
		return SiteConfig{}, fmt.Errorf("无效的站点标识 %q（仅允许字母、数字、下划线和短横线）", siteID)
	}

	var cfg SiteConfig
	if preset, ok := ptcatalog.FindBuiltinByID(id); ok {
		cfg = preset
	} else if drv == ptcatalog.DriverMTeamAPI || (drv == "" && (id == "mteam" || id == "m-team")) {
		cfg = defaultMTeamConfig(id)
	} else {
		cfg = defaultNexusPHPConfig(id)
	}

	// Optional hot-override YAML files on disk: <stateDir>/site-configs/<id>.yaml or data/site-configs/<id>.yaml
	if id != "" {
		var candidates []string
		for _, dir := range siteConfigDirs(stateDir) {
			candidates = append(candidates,
				filepath.Join(dir, id+".yaml"),
				filepath.Join(dir, id+".yml"),
			)
		}
		for _, path := range candidates {
			raw, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			if err := yaml.Unmarshal(raw, &cfg); err != nil {
				return cfg, fmt.Errorf("解析站点配置 %s 失败: %w", path, err)
			}
			cfg.Source = "custom"
			break
		}
	}

	if strings.TrimSpace(inlineYAML) != "" {
		if err := yaml.Unmarshal([]byte(inlineYAML), &cfg); err != nil {
			return cfg, fmt.Errorf("解析自定义站点 YAML 失败: %w", err)
		}
		cfg.Source = "custom"
	}

	if drv != "" {
		cfg.Driver = drv
	}
	if cfg.ID == "" {
		cfg.ID = id
	}
	if cfg.ID == "" {
		cfg.ID = cfg.Driver
	}
	cfg.Normalize()
	return cfg, nil
}

// listAllSiteConfigs merges built-in presets with custom YAML files under site-configs directories.
func listAllSiteConfigs(stateDir string) []SiteConfig {
	byID := make(map[string]SiteConfig)
	for _, p := range ptcatalog.BuiltinPresets() {
		byID[p.ID] = p
	}

	// Load lower-priority data/site-configs first, then higher-priority <stateDir>/site-configs.
	dirs := siteConfigDirs(stateDir)
	for i := len(dirs) - 1; i >= 0; i-- {
		entries, err := os.ReadDir(dirs[i])
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if strings.HasPrefix(name, "_") {
				continue
			}
			ext := strings.ToLower(filepath.Ext(name))
			if ext != ".yaml" && ext != ".yml" {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dirs[i], name))
			if err != nil {
				continue
			}
			baseID := strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
			var cfg SiteConfig
			if existing, ok := byID[baseID]; ok {
				cfg = existing.Clone()
			} else {
				cfg = defaultNexusPHPConfig(baseID)
			}
			if err := yaml.Unmarshal(raw, &cfg); err != nil {
				continue
			}
			if cfg.ID == "" {
				cfg.ID = baseID
			}
			cfg.ID = strings.ToLower(strings.TrimSpace(cfg.ID))
			if !validSiteIDRE.MatchString(cfg.ID) {
				continue
			}
			cfg.Source = "custom"
			cfg.Normalize()
			byID[cfg.ID] = cfg
		}
	}

	out := make([]SiteConfig, 0, len(byID))
	for _, cfg := range byID {
		out = append(out, cfg)
	}
	ptcatalog.SortPresets(out)
	return out
}
