package gcfg

import (
	"fmt"
	"hash/fnv"
	"strings"
)

// PluginHostPolicy defines host-enforced scheduling, QPS limiting, concurrency bounds,
// and Emby user routing rules managed uniformly by Hexgate core.
type PluginHostPolicy struct {
	QPS                float64         `yaml:"qps,omitempty" json:"qps,omitempty"`
	DownloadQPS        float64         `yaml:"download_qps,omitempty" json:"download_qps,omitempty"`
	MinIntervalSec     float64         `yaml:"min_interval_sec,omitempty" json:"min_interval_sec,omitempty"`
	JitterRatio        float64         `yaml:"jitter_ratio,omitempty" json:"jitter_ratio,omitempty"`
	MaxConcurrent      int             `yaml:"max_concurrent,omitempty" json:"max_concurrent,omitempty"`
	LoadBalanceEnabled bool            `yaml:"load_balance_enabled,omitempty" json:"load_balance_enabled,omitempty"`
	Priority           int             `yaml:"priority,omitempty" json:"priority,omitempty"`
	Role               string          `yaml:"role,omitempty" json:"role,omitempty"`
	BoundEmbyUsers     []BoundEmbyUser `yaml:"bound_emby_users,omitempty" json:"bound_emby_users,omitempty"`
}

// PluginInstance describes one configured external storage plugin instance plus its host policy.
type PluginInstance struct {
	ID          string           `yaml:"id" json:"id"`
	Name        string           `yaml:"name" json:"name"`
	Category    string           `yaml:"category,omitempty" json:"category,omitempty"` // ""|"storage"|"source"|"downloader"
	Type        string           `yaml:"type" json:"type"`
	Enabled     bool             `yaml:"enabled" json:"enabled"`
	BaseURL     string           `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	RootPath    string           `yaml:"root_path,omitempty" json:"root_path,omitempty"`
	Username    string           `yaml:"username,omitempty" json:"username,omitempty"`
	Password    string           `yaml:"password,omitempty" json:"password,omitempty"`
	Token       string           `yaml:"token,omitempty" json:"token,omitempty"`
	StreamMode  string           `yaml:"stream_mode,omitempty" json:"stream_mode,omitempty"`
	InsecureTLS bool             `yaml:"insecure_tls,omitempty" json:"insecure_tls,omitempty"`
	Extra       map[string]any   `yaml:"extra,omitempty" json:"extra,omitempty"`
	HostPolicy  PluginHostPolicy `yaml:"host_policy,omitempty" json:"host_policy,omitempty"`
}

// PluginsConfig stores all unified external plugin instances.
type PluginsConfig struct {
	Migrated  bool             `yaml:"migrated,omitempty" json:"migrated,omitempty"`
	Instances []PluginInstance `yaml:"instances,omitempty" json:"instances,omitempty"`
}

// NormalizePluginStorageType canonicalizes storage type aliases (e.g. "alist" -> "openlist").
func NormalizePluginStorageType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "alist", "openlist":
		return "openlist"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// ToPluginInstance converts a legacy StorageEntry into a unified PluginInstance.
func (s StorageEntry) ToPluginInstance() PluginInstance {
	pluginType := NormalizePluginStorageType(s.Type)
	name := strings.TrimSpace(s.Name)
	return PluginInstance{
		ID:          defaultPluginInstanceID(pluginType, name, 0),
		Name:        name,
		Type:        pluginType,
		Enabled:     s.Enabled,
		BaseURL:     strings.TrimSpace(s.BaseURL),
		RootPath:    strings.TrimSpace(s.RootPath),
		Username:    s.Username,
		Password:    s.Password,
		Token:       s.Token,
		StreamMode:  strings.TrimSpace(s.StreamMode),
		InsecureTLS: s.InsecureTLS,
	}
}

// NormalizedCategory returns the canonical plugin category ("storage" | "source" | "downloader").
// Empty categories infer well-known non-storage plugin types and otherwise default to "storage".
func (p PluginInstance) NormalizedCategory() string {
	switch strings.ToLower(strings.TrimSpace(p.Category)) {
	case "source":
		return "source"
	case "downloader":
		return "downloader"
	case "storage":
		return "storage"
	}
	switch strings.ToLower(strings.TrimSpace(p.Type)) {
	case "pansou", "tg", "http", "torznab", "pt":
		return "source"
	case "qbittorrent", "transmission":
		return "downloader"
	default:
		return "storage"
	}
}

// ToStorageEntry projects a PluginInstance back to a legacy StorageEntry for backward compatibility.
func (p PluginInstance) ToStorageEntry() StorageEntry {
	return StorageEntry{
		Name:        strings.TrimSpace(p.Name),
		Type:        NormalizePluginStorageType(p.Type),
		Enabled:     p.Enabled,
		BaseURL:     strings.TrimSpace(p.BaseURL),
		RootPath:    strings.TrimSpace(p.RootPath),
		Username:    p.Username,
		Password:    p.Password,
		Token:       p.Token,
		StreamMode:  strings.TrimSpace(p.StreamMode),
		InsecureTLS: p.InsecureTLS,
	}
}

// MatchesEmbyUser reports whether this instance is explicitly bound to userID.
func (p PluginInstance) MatchesEmbyUser(userID string) bool {
	target := strings.TrimSpace(userID)
	if target == "" {
		return false
	}
	for _, bound := range p.HostPolicy.BoundEmbyUsers {
		if strings.TrimSpace(bound.ID) == target {
			return true
		}
	}
	return false
}

// DefaultPluginInstanceID builds a safe, deterministic instance ID without slashes or percent signs.
func DefaultPluginInstanceID(pluginType, name string) string {
	return defaultPluginInstanceID(pluginType, name, 0)
}

func defaultPluginInstanceID(pluginType, name string, index int) string {
	t := NormalizePluginStorageType(pluginType)
	if t == "" {
		t = "plugin"
	}
	slug := sanitizeInstanceSlug(name)
	if slug == "" {
		trimmed := strings.TrimSpace(name)
		if trimmed != "" {
			h := fnv.New32a()
			_, _ = h.Write([]byte(trimmed))
			slug = fmt.Sprintf("%06x", h.Sum32()&0xffffff)
		} else {
			slug = fmt.Sprintf("%d", index+1)
		}
	}
	return t + "-" + slug
}

func sanitizeInstanceSlug(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	var b strings.Builder
	prevDash := false
	for _, r := range raw {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func (p *PluginHostPolicy) normalize() {
	if p.QPS < 0 {
		p.QPS = 0
	}
	if p.DownloadQPS < 0 {
		p.DownloadQPS = 0
	}
	if p.MinIntervalSec < 0 {
		p.MinIntervalSec = 0
	}
	if p.JitterRatio < 0 {
		p.JitterRatio = 0
	}
	if p.JitterRatio > 1 {
		p.JitterRatio = 1
	}
	if p.MaxConcurrent < 0 {
		p.MaxConcurrent = 0
	}
	p.Role = strings.TrimSpace(strings.ToLower(p.Role))
	if len(p.BoundEmbyUsers) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(p.BoundEmbyUsers))
	clean := make([]BoundEmbyUser, 0, len(p.BoundEmbyUsers))
	for _, u := range p.BoundEmbyUsers {
		id := strings.TrimSpace(u.ID)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		clean = append(clean, BoundEmbyUser{
			ID:   id,
			Name: strings.TrimSpace(u.Name),
		})
	}
	p.BoundEmbyUsers = clean
}

func isActivePluginInstance(inst *PluginInstance) bool {
	if inst == nil || !inst.Enabled {
		return false
	}
	t := NormalizePluginStorageType(inst.Type)
	if t == "" {
		return false
	}
	if t == "webdav" || t == "openlist" {
		return strings.TrimSpace(inst.BaseURL) != "" && strings.TrimSpace(inst.Name) != ""
	}
	return strings.TrimSpace(inst.Name) != ""
}

func (c *Config) applyPluginDefaultsAndMigrate() {
	if c == nil {
		return
	}
	if !c.Plugins.Migrated && len(c.Plugins.Instances) == 0 && len(c.Storages) > 0 {
		migrated := make([]PluginInstance, 0, len(c.Storages))
		for i, s := range c.Storages {
			inst := s.ToPluginInstance()
			if inst.ID == "" {
				inst.ID = defaultPluginInstanceID(inst.Type, inst.Name, i)
			}
			migrated = append(migrated, inst)
		}
		c.Plugins.Instances = migrated
		c.Plugins.Migrated = true
	}

	if len(c.Plugins.Instances) == 0 {
		if c.Plugins.Migrated {
			c.SyncStoragesFromPlugins()
		}
		return
	}
	c.Plugins.Migrated = true

	usedIDs := make(map[string]struct{}, len(c.Plugins.Instances))
	for i := range c.Plugins.Instances {
		inst := &c.Plugins.Instances[i]
		inst.Type = NormalizePluginStorageType(inst.Type)
		inst.Category = inst.NormalizedCategory()
		inst.Name = strings.TrimSpace(inst.Name)
		inst.BaseURL = strings.TrimSpace(inst.BaseURL)
		inst.RootPath = strings.TrimSpace(inst.RootPath)
		inst.StreamMode = strings.TrimSpace(inst.StreamMode)
		inst.HostPolicy.normalize()

		baseID := strings.TrimSpace(inst.ID)
		if baseID == "" {
			baseID = defaultPluginInstanceID(inst.Type, inst.Name, i)
		}
		candidate := baseID
		for suffix := 2; ; suffix++ {
			if _, exists := usedIDs[candidate]; !exists {
				break
			}
			candidate = fmt.Sprintf("%s-%d", baseID, suffix)
		}
		usedIDs[candidate] = struct{}{}
		inst.ID = candidate
	}

	c.SyncStoragesFromPlugins()
}

// SyncStoragesFromPlugins keeps legacy Config.Storages synchronized from storage PluginInstances.
func (c *Config) SyncStoragesFromPlugins() {
	if c == nil {
		return
	}
	out := make([]StorageEntry, 0, len(c.Plugins.Instances))
	for _, inst := range c.Plugins.Instances {
		if inst.NormalizedCategory() != "storage" {
			continue
		}
		if NormalizePluginStorageType(inst.Type) == "115" {
			continue
		}
		out = append(out, inst.ToStorageEntry())
	}
	c.Storages = out
}

// ActivePluginInstances returns enabled storage plugin instances, optionally filtered by plugin type.
// When Plugins.Instances is empty, it transparently projects legacy Config.Storages.
func (c *Config) ActivePluginInstances(types ...string) []PluginInstance {
	return c.ActivePluginInstancesByCategory("storage", types...)
}

// ActivePluginInstancesByCategory returns enabled plugin instances belonging to category
// ("storage" | "source" | "downloader", or "" for all categories), optionally filtered by type.
func (c *Config) ActivePluginInstancesByCategory(category string, types ...string) []PluginInstance {
	if c == nil {
		return nil
	}
	wantCat := strings.ToLower(strings.TrimSpace(category))
	var allowed map[string]struct{}
	if len(types) > 0 {
		allowed = make(map[string]struct{}, len(types))
		for _, t := range types {
			if norm := NormalizePluginStorageType(t); norm != "" {
				allowed[norm] = struct{}{}
			}
		}
	}

	var candidates []PluginInstance
	if len(c.Plugins.Instances) > 0 {
		candidates = c.Plugins.Instances
	} else if (wantCat == "" || wantCat == "storage") && len(c.Storages) > 0 {
		candidates = make([]PluginInstance, 0, len(c.Storages))
		for i, s := range c.Storages {
			inst := s.ToPluginInstance()
			if inst.ID == "" {
				inst.ID = defaultPluginInstanceID(inst.Type, inst.Name, i)
			}
			candidates = append(candidates, inst)
		}
	}

	out := make([]PluginInstance, 0, len(candidates))
	for i := range candidates {
		inst := candidates[i]
		if !isActivePluginInstance(&inst) {
			continue
		}
		if wantCat != "" && inst.NormalizedCategory() != wantCat {
			continue
		}
		if len(allowed) > 0 {
			if _, ok := allowed[NormalizePluginStorageType(inst.Type)]; !ok {
				continue
			}
		}
		out = append(out, inst)
	}
	return out
}

// FindPluginInstance looks up an active storage plugin instance by ID or Name (case-insensitive).
// An empty key returns the first active storage instance, if any.
func (c *Config) FindPluginInstance(nameOrID string) *PluginInstance {
	target := strings.TrimSpace(nameOrID)
	active := c.ActivePluginInstances()
	if target == "" {
		if len(active) > 0 {
			cp := active[0]
			return &cp
		}
		return nil
	}
	for i := range active {
		if strings.EqualFold(strings.TrimSpace(active[i].ID), target) ||
			strings.EqualFold(strings.TrimSpace(active[i].Name), target) {
			cp := active[i]
			return &cp
		}
	}
	return nil
}

// FindPluginInstanceAny looks up any plugin instance (storage/source/downloader, enabled or disabled)
// by ID or Name (case-insensitive).
func (c *Config) FindPluginInstanceAny(nameOrID string) *PluginInstance {
	if c == nil {
		return nil
	}
	target := strings.TrimSpace(nameOrID)
	if target == "" {
		return nil
	}
	for i := range c.Plugins.Instances {
		inst := c.Plugins.Instances[i]
		if strings.EqualFold(strings.TrimSpace(inst.ID), target) ||
			strings.EqualFold(strings.TrimSpace(inst.Name), target) {
			cp := inst
			return &cp
		}
	}
	return c.FindPluginInstance(target)
}
