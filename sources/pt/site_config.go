package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

var validSiteIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// SiteConfig declaratively describes a PT site's protocol, endpoints, selectors, and timezone.
// Built-in presets can be overridden by placing <site_id>.yaml in data/site-configs/ or via instance extra yaml.
type SiteConfig struct {
	ID            string            `yaml:"id" json:"id"`
	Name          string            `yaml:"name" json:"name"`
	Driver        string            `yaml:"driver" json:"driver"` // "nexusphp" | "mteam_api"
	BaseURL       string            `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	APIURL        string            `yaml:"api_url,omitempty" json:"api_url,omitempty"`
	Timezone      string            `yaml:"timezone,omitempty" json:"timezone,omitempty"`
	SearchPath    string            `yaml:"search_path,omitempty" json:"search_path,omitempty"`
	SearchParam   string            `yaml:"search_param,omitempty" json:"search_param,omitempty"`
	SearchAreaKey string            `yaml:"search_area_key,omitempty" json:"search_area_key,omitempty"`
	IMDbAreaVal   string            `yaml:"imdb_area_val,omitempty" json:"imdb_area_val,omitempty"`
	DoubanAreaVal string            `yaml:"douban_area_val,omitempty" json:"douban_area_val,omitempty"`
	TitleAreaVal  string            `yaml:"title_area_val,omitempty" json:"title_area_val,omitempty"`
	ExtraQuery    map[string]string `yaml:"extra_query,omitempty" json:"extra_query,omitempty"`
	Headers       map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	DownloadPath  string            `yaml:"download_path,omitempty" json:"download_path,omitempty"`
	Selectors     NexusPHPSelectors `yaml:"selectors,omitempty" json:"selectors,omitempty"`
	AuthHints     []string          `yaml:"auth_hints,omitempty" json:"auth_hints,omitempty"`
}

// NexusPHPSelectors configures HTML table matching heuristics for NexusPHP-family sites.
type NexusPHPSelectors struct {
	TableClass    string   `yaml:"table_class,omitempty" json:"table_class,omitempty"`
	TitleLinkHint string   `yaml:"title_link_hint,omitempty" json:"title_link_hint,omitempty"`
	DownloadHint  string   `yaml:"download_hint,omitempty" json:"download_hint,omitempty"`
	FreeClasses   []string `yaml:"free_classes,omitempty" json:"free_classes,omitempty"`
	HalfClasses   []string `yaml:"half_classes,omitempty" json:"half_classes,omitempty"`
	HRClasses     []string `yaml:"hr_classes,omitempty" json:"hr_classes,omitempty"`
	HRTextHints   []string `yaml:"hr_text_hints,omitempty" json:"hr_text_hints,omitempty"`
}

func defaultNexusPHPConfig(siteID string) SiteConfig {
	if siteID == "" {
		siteID = "nexusphp"
	}
	return SiteConfig{
		ID:            siteID,
		Name:          siteID,
		Driver:        "nexusphp",
		Timezone:      "Asia/Shanghai",
		SearchPath:    "/torrents.php",
		SearchParam:   "search",
		SearchAreaKey: "search_area",
		TitleAreaVal:  "0",
		IMDbAreaVal:   "4",
		DoubanAreaVal: "5",
		DownloadPath:  "/download.php?id=%s",
		Selectors: NexusPHPSelectors{
			TableClass:    "torrents",
			TitleLinkHint: "details.php",
			DownloadHint:  "download.php",
			FreeClasses:   []string{"pro_free", "pro_free2up", "free", "2xfree"},
			HalfClasses:   []string{"pro_50pctdown", "pro_50pctdown2up", "50%", "halfdown"},
			HRClasses:     []string{"hitandrun", "hit_run", "hr", "h_r"},
			HRTextHints:   []string{"h&r", "hit and run", "hit&run"},
		},
		AuthHints: []string{"login.php", "takelogin.php", "请先登录", "not logged in"},
	}
}

func defaultMTeamConfig(siteID string) SiteConfig {
	if siteID == "" {
		siteID = "mteam"
	}
	return SiteConfig{
		ID:       siteID,
		Name:     "M-Team",
		Driver:   "mteam_api",
		BaseURL:  "https://kp.m-team.cc",
		APIURL:   "https://api.m-team.cc",
		Timezone: "Asia/Shanghai",
	}
}

func loadSiteConfig(siteID, driverOverride, stateDir, inlineYAML string) (SiteConfig, error) {
	id := strings.ToLower(strings.TrimSpace(siteID))
	drv := strings.ToLower(strings.TrimSpace(driverOverride))
	if id != "" && !validSiteIDRE.MatchString(id) {
		return SiteConfig{}, fmt.Errorf("无效的站点标识 %q（仅允许字母、数字、下划线和短横线）", siteID)
	}

	var cfg SiteConfig
	if drv == "mteam_api" || (drv == "" && (id == "mteam" || id == "m-team")) {
		cfg = defaultMTeamConfig(id)
	} else {
		cfg = defaultNexusPHPConfig(id)
	}

	// Optional hot-override YAML files on disk: <stateDir>/site-configs/<id>.yaml or data/site-configs/<id>.yaml
	if id != "" {
		candidates := []string{
			filepath.Join("data", "site-configs", id+".yaml"),
			filepath.Join("data", "site-configs", id+".yml"),
		}
		if strings.TrimSpace(stateDir) != "" {
			candidates = append([]string{
				filepath.Join(stateDir, "site-configs", id+".yaml"),
				filepath.Join(stateDir, "site-configs", id+".yml"),
			}, candidates...)
		}
		for _, path := range candidates {
			raw, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			if err := yaml.Unmarshal(raw, &cfg); err != nil {
				return cfg, fmt.Errorf("解析站点配置 %s 失败: %w", path, err)
			}
			break
		}
	}

	if strings.TrimSpace(inlineYAML) != "" {
		if err := yaml.Unmarshal([]byte(inlineYAML), &cfg); err != nil {
			return cfg, fmt.Errorf("解析自定义站点 YAML 失败: %w", err)
		}
	}

	if drv != "" {
		cfg.Driver = drv
	}
	if cfg.Driver == "" {
		cfg.Driver = "nexusphp"
	}
	if cfg.ID == "" {
		cfg.ID = id
	}
	if cfg.ID == "" {
		cfg.ID = cfg.Driver
	}
	if cfg.Timezone == "" {
		cfg.Timezone = "Asia/Shanghai"
	}
	if cfg.Driver == "nexusphp" {
		def := defaultNexusPHPConfig(cfg.ID)
		if cfg.SearchPath == "" {
			cfg.SearchPath = def.SearchPath
		}
		if cfg.SearchParam == "" {
			cfg.SearchParam = def.SearchParam
		}
		if cfg.Selectors.TableClass == "" {
			cfg.Selectors.TableClass = def.Selectors.TableClass
		}
		if cfg.Selectors.TitleLinkHint == "" {
			cfg.Selectors.TitleLinkHint = def.Selectors.TitleLinkHint
		}
		if cfg.Selectors.DownloadHint == "" {
			cfg.Selectors.DownloadHint = def.Selectors.DownloadHint
		}
		if len(cfg.Selectors.FreeClasses) == 0 {
			cfg.Selectors.FreeClasses = def.Selectors.FreeClasses
		}
		if len(cfg.Selectors.HalfClasses) == 0 {
			cfg.Selectors.HalfClasses = def.Selectors.HalfClasses
		}
		if len(cfg.Selectors.HRClasses) == 0 {
			cfg.Selectors.HRClasses = def.Selectors.HRClasses
		}
		if len(cfg.Selectors.HRTextHints) == 0 {
			cfg.Selectors.HRTextHints = def.Selectors.HRTextHints
		}
		if len(cfg.AuthHints) == 0 {
			cfg.AuthHints = def.AuthHints
		}
	}
	return cfg, nil
}
