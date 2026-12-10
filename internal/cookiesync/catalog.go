package cookiesync

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin/ptcatalog"
)

var validSiteIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// LoadSiteCatalog merges built-in PT site presets with custom YAML files in <dataDir>/site-configs/.
// It also seeds _template.yaml into <dataDir>/site-configs/ if missing.
func LoadSiteCatalog(dataDir string) []ptcatalog.SitePreset {
	byID := make(map[string]ptcatalog.SitePreset)
	for _, p := range ptcatalog.BuiltinPresets() {
		byID[p.ID] = p
	}

	if dir := siteConfigsDir(dataDir); dir != "" {
		ensureTemplate(dir)
		entries, err := os.ReadDir(dir)
		if err == nil {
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
				raw, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					continue
				}
				baseID := strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
				var cfg ptcatalog.SitePreset
				if existing, ok := byID[baseID]; ok {
					cfg = existing.Clone()
				} else {
					cfg = ptcatalog.DefaultNexusPHPPreset(baseID)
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
	}

	out := make([]ptcatalog.SitePreset, 0, len(byID))
	for _, p := range byID {
		out = append(out, p)
	}
	ptcatalog.SortPresets(out)
	return out
}

func siteConfigsDir(dataDir string) string {
	d := strings.TrimSpace(dataDir)
	if d == "" {
		d = "data"
	}
	return filepath.Join(d, "site-configs")
}

func ensureTemplate(dir string) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	tpl := filepath.Join(dir, "_template.yaml")
	if _, err := os.Stat(tpl); err == nil {
		return
	}
	_ = os.WriteFile(tpl, []byte(ptcatalog.TemplateYAML()), 0o644)
}
