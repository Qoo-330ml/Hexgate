package pluginhost

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const (
	// PluginPackageSchemaV1 identifies a single-plugin remote distribution manifest.
	PluginPackageSchemaV1 = "hexgate.plugin.v1"
	// PluginRegistrySchemaV1 identifies a multi-plugin remote index manifest.
	PluginRegistrySchemaV1 = "hexgate.registry.v1"

	defaultMaxPluginUploadBytes  = 128 << 20 // 128 MiB
	defaultMaxPluginExtractBytes = 256 << 20 // 256 MiB
	maxManifestFetchBytes        = 4 << 20   // 4 MiB
)

var validPluginIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// PluginInstallEnabled reports whether runtime plugin package installation is enabled.
func PluginInstallEnabled() bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("HEXGATE_ALLOW_PLUGIN_INSTALL")))
	switch raw {
	case "0", "false", "no", "off", "disabled":
		return false
	default:
		return true
	}
}

// HostPlatformKey returns "<GOOS>/<GOARCH>", e.g. "linux/amd64".
func HostPlatformKey() string {
	return runtime.GOOS + "/" + runtime.GOARCH
}

// HostEnvironmentInfo describes the runtime host platform and plugin install status.
type HostEnvironmentInfo struct {
	OS             string `json:"os"`
	Arch           string `json:"arch"`
	Platform       string `json:"platform"`
	InstallEnabled bool   `json:"install_enabled"`
	InstallRoot    string `json:"install_root"`
}

// PackageArtifactSpec describes one platform-specific downloadable artifact in a plugin manifest.
type PackageArtifactSpec struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size,omitempty"`
}

// PluginPackageManifest is the JSON schema for single-plugin remote distribution (hexgate.plugin.v1).
type PluginPackageManifest struct {
	Schema         string                         `json:"schema"`
	ID             string                         `json:"id"`
	Category       string                         `json:"category,omitempty"`
	DisplayName    string                         `json:"display_name,omitempty"`
	Version        string                         `json:"version,omitempty"`
	APIVersion     string                         `json:"api_version,omitempty"`
	MinCoreVersion string                         `json:"min_core_version,omitempty"`
	Description    string                         `json:"description,omitempty"`
	ReleasedAt     string                         `json:"released_at,omitempty"`
	Artifacts      map[string]PackageArtifactSpec `json:"artifacts"`
}

// PluginRegistryEntry describes one plugin in a multi-plugin index (hexgate.registry.v1).
type PluginRegistryEntry struct {
	ID               string `json:"id"`
	Category         string `json:"category,omitempty"`
	DisplayName      string `json:"display_name,omitempty"`
	Version          string `json:"version,omitempty"`
	Description      string `json:"description,omitempty"`
	ManifestURL      string `json:"manifest_url"`
	Installed        bool   `json:"installed,omitempty"`
	InstalledVersion string `json:"installed_version,omitempty"`
	InstalledSource  string `json:"installed_source,omitempty"`
	HasUpdate        bool   `json:"has_update,omitempty"`
}

// PluginRegistryIndex is the JSON schema for multi-plugin remote indexes (hexgate.registry.v1).
type PluginRegistryIndex struct {
	Schema    string                `json:"schema"`
	Name      string                `json:"name,omitempty"`
	UpdatedAt string                `json:"updated_at,omitempty"`
	Plugins   []PluginRegistryEntry `json:"plugins"`
}

// InstalledPluginRecord persists install provenance for one externally installed plugin.
type InstalledPluginRecord struct {
	ID            string `json:"id"`
	Category      string `json:"category"`
	DisplayName   string `json:"display_name,omitempty"`
	Version       string `json:"version,omitempty"`
	APIVersion    string `json:"api_version,omitempty"`
	BinaryName    string `json:"binary_name"`
	BinaryPath    string `json:"binary_path"`
	SHA256        string `json:"sha256"`
	Size          int64  `json:"size,omitempty"`
	InstallMethod string `json:"install_method"` // "upload" | "url" | "manifest_url"
	SourceURL     string `json:"source_url,omitempty"`
	InstalledAt   string `json:"installed_at"`
	UpdatedAt     string `json:"updated_at"`
}

type installedMetadataFile struct {
	Version int                              `json:"version"`
	Plugins map[string]InstalledPluginRecord `json:"plugins"`
}

// PluginPackageView combines live discovery metadata with persisted install provenance.
type PluginPackageView struct {
	PluginDescriptor
	InstallMeta *InstalledPluginRecord `json:"install_meta,omitempty"`
	CanUpgrade  bool                   `json:"can_upgrade,omitempty"`
}

// PackageListResponse is returned by ListPackages.
type PackageListResponse struct {
	Host     HostEnvironmentInfo `json:"host"`
	Packages []PluginPackageView `json:"packages"`
}

// InstallOptions configures a local upload or remote URL installation.
type InstallOptions struct {
	URL            string
	PluginID       string // optional selector when URL points to a registry index
	ExpectedSHA256 string
	AuthHeader     string
	ProxyURL       string
	AllowOverwrite bool
	SourceURL      string // provenance URL recorded for manifest-based upgrades
	InstallMethod  string
}

// InspectURLResult summarizes what a remote plugin URL points to prior to installation.
type InspectURLResult struct {
	Kind               string                 `json:"kind"` // "manifest" | "registry" | "artifact"
	URL                string                 `json:"url"`
	HostPlatform       string                 `json:"host_platform"`
	PlatformSupported  bool                   `json:"platform_supported"`
	AvailablePlatforms []string               `json:"available_platforms,omitempty"`
	Manifest           *PluginPackageManifest `json:"manifest,omitempty"`
	MatchedArtifact    *PackageArtifactSpec   `json:"matched_artifact,omitempty"`
	Registry           *PluginRegistryIndex   `json:"registry,omitempty"`
	Filename           string                 `json:"filename,omitempty"`
	ContentLength      int64                  `json:"content_length,omitempty"`
	Existing           bool                   `json:"existing,omitempty"`
	ExistingVersion    string                 `json:"existing_version,omitempty"`
	ExistingSource     string                 `json:"existing_source,omitempty"`
	HasUpdate          bool                   `json:"has_update,omitempty"`
}

// InstallResult reports the outcome of an installation or upgrade.
type InstallResult struct {
	OK              bool              `json:"ok"`
	Package         PluginPackageView `json:"package"`
	Replaced        bool              `json:"replaced,omitempty"`
	PreviousVersion string            `json:"previous_version,omitempty"`
}

// CheckUpdateResult reports whether a manifest-installed plugin has a newer remote version.
type CheckUpdateResult struct {
	PluginID       string `json:"plugin_id"`
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	HasUpdate      bool   `json:"has_update"`
	ReleasedAt     string `json:"released_at,omitempty"`
	SourceURL      string `json:"source_url,omitempty"`
	PlatformOK     bool   `json:"platform_ok"`
}

// UninstallResult reports the outcome of uninstalling an external plugin binary.
type UninstallResult struct {
	OK              bool   `json:"ok"`
	DeletedID       string `json:"deleted_id"`
	FallbackBuiltin bool   `json:"fallback_builtin,omitempty"`
	RemovedState    bool   `json:"removed_state,omitempty"`
}

// PluginConflictError indicates a plugin with the same ID already exists and AllowOverwrite was false.
type PluginConflictError struct {
	PluginID        string
	ExistingVersion string
	IncomingVersion string
	ExistingSource  string
}

func (e *PluginConflictError) Error() string {
	return fmt.Sprintf("插件「%s」已存在（当前版本 %s，待安装版本 %s），如需覆盖升级请确认覆盖", e.PluginID, e.ExistingVersion, e.IncomingVersion)
}

func (m *Manager) installedMetadataPath() string {
	return filepath.Join(m.InstallRoot(), "installed.json")
}

func (m *Manager) ensureInstallDirs() error {
	root := m.InstallRoot()
	for _, sub := range []string{"drivers", "sources", "downloaders", "staging", "state"} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			return fmt.Errorf("初始化插件安装目录失败: %w", err)
		}
	}
	// Guarantee installRoot subdirs are registered at highest priority in m.pluginDirs.
	extDirs := []string{
		filepath.Join(root, "drivers"),
		filepath.Join(root, "sources"),
		filepath.Join(root, "downloaders"),
	}
	m.mu.Lock()
	m.pluginDirs = dedupeDirs(append(extDirs, m.pluginDirs...))
	m.mu.Unlock()
	return nil
}

func (m *Manager) loadInstalledMetadata() installedMetadataFile {
	out := installedMetadataFile{
		Version: 1,
		Plugins: map[string]InstalledPluginRecord{},
	}
	raw, err := os.ReadFile(m.installedMetadataPath())
	if err != nil {
		return out
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		out.Plugins = map[string]InstalledPluginRecord{}
		return out
	}
	if out.Plugins == nil {
		out.Plugins = map[string]InstalledPluginRecord{}
	}
	if out.Version == 0 {
		out.Version = 1
	}
	return out
}

func (m *Manager) saveInstalledMetadata(meta installedMetadataFile) error {
	if meta.Version == 0 {
		meta.Version = 1
	}
	if meta.Plugins == nil {
		meta.Plugins = map[string]InstalledPluginRecord{}
	}
	path := m.installedMetadataPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func categoryTargetSubdirAndPrefix(cat vfsplugin.PluginCategory) (subdir, prefix string) {
	switch vfsplugin.NormalizeCategory(cat) {
	case vfsplugin.CategorySource:
		return "sources", "hexgate-source-"
	case vfsplugin.CategoryDownloader:
		return "downloaders", "hexgate-downloader-"
	default:
		return "drivers", "hexgate-driver-"
	}
}

func newInstallerHTTPClient(proxyURL string, timeout time.Duration) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if raw := strings.TrimSpace(proxyURL); raw != "" {
		switch strings.ToLower(raw) {
		case "direct", "none", "off":
			tr.Proxy = nil
		default:
			u, err := neturl.Parse(raw)
			if err != nil || u.Scheme == "" || u.Host == "" {
				return nil, fmt.Errorf("代理地址格式无效: %s", raw)
			}
			tr.Proxy = http.ProxyURL(u)
		}
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}, nil
}

func validateRemotePluginURL(raw string) (*neturl.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("下载链接不能为空")
	}
	u, err := neturl.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("链接格式无效: %w", err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("仅支持 http:// 或 https:// 协议链接")
	}
	if strings.TrimSpace(u.Host) == "" {
		return nil, fmt.Errorf("链接缺少主机名")
	}
	return u, nil
}

func isTokenQueryParam(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "token", "access_token", "private_token", "auth_token":
		return true
	default:
		return false
	}
}

func isGitHubHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if idx := strings.LastIndex(h, ":"); idx > 0 {
		h = h[:idx]
	}
	return h == "raw.githubusercontent.com" || h == "github.com" || h == "api.github.com"
}

// extractRemoteURLAndAuth parses optional embedded credentials from a remote plugin URL
// (userinfo such as https://<token>@host/path, https://bearer:<token>@host/path,
// https://user:pass@host/path, or query params ?token=/access_token=/private_token=/auth_token=).
// It returns:
//   - requestURL: URL sent on the wire (userinfo always stripped; GitHub token query params stripped)
//   - sanitizedURL: credential-free URL safe to display and persist in installed.json
//   - effectiveAuth: explicitAuthHeader if set, otherwise derived from URL credentials
func extractRemoteURLAndAuth(rawURL, explicitAuthHeader string) (requestURL, sanitizedURL, effectiveAuth string, err error) {
	u, err := validateRemotePluginURL(rawURL)
	if err != nil {
		return "", "", "", err
	}

	effectiveAuth = strings.TrimSpace(explicitAuthHeader)

	reqU := *u
	reqU.User = nil
	sanU := *u
	sanU.User = nil

	if u.User != nil && effectiveAuth == "" {
		user := strings.TrimSpace(u.User.Username())
		pass, hasPass := u.User.Password()
		pass = strings.TrimSpace(pass)
		switch {
		case (!hasPass || pass == "") && user != "":
			effectiveAuth = "Bearer " + user
		case hasPass && pass != "":
			switch strings.ToLower(user) {
			case "", "bearer", "token", "x-access-token", "oauth2", "pat", "gh", "github":
				effectiveAuth = "Bearer " + pass
			default:
				effectiveAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
			}
		}
	}

	if q := u.Query(); len(q) > 0 {
		sanQ := neturl.Values{}
		reqQ := neturl.Values{}
		stripReqToken := isGitHubHost(u.Host)
		for k, vals := range q {
			if isTokenQueryParam(k) {
				if effectiveAuth == "" {
					for _, v := range vals {
						if tv := strings.TrimSpace(v); tv != "" {
							effectiveAuth = "Bearer " + tv
							break
						}
					}
				}
				if !stripReqToken {
					reqQ[k] = vals
				}
				continue
			}
			sanQ[k] = vals
			reqQ[k] = vals
		}
		sanU.RawQuery = sanQ.Encode()
		reqU.RawQuery = reqQ.Encode()
	}

	return reqU.String(), sanU.String(), effectiveAuth, nil
}

func applyOptionalAuthHeader(req *http.Request, authHeader string) {
	raw := strings.TrimSpace(authHeader)
	if raw == "" {
		return
	}
	if idx := strings.Index(raw, ":"); idx > 0 {
		k := strings.TrimSpace(raw[:idx])
		v := strings.TrimSpace(raw[idx+1:])
		if k != "" && v != "" && !strings.ContainsAny(k, " \t\r\n") {
			req.Header.Set(k, v)
			return
		}
	}
	if strings.Contains(raw, " ") {
		req.Header.Set("Authorization", raw)
	} else {
		req.Header.Set("Authorization", "Bearer "+raw)
	}
}

func resolveRelativeArtifactURL(baseURL, target string) (string, error) {
	t := strings.TrimSpace(target)
	if t == "" {
		return "", fmt.Errorf("产物下载链接不能为空")
	}
	bu, err := neturl.Parse(baseURL)
	if err != nil {
		return "", err
	}
	tu, err := neturl.Parse(t)
	if err != nil {
		return "", err
	}
	resolved := bu.ResolveReference(tu)
	if _, err := validateRemotePluginURL(resolved.String()); err != nil {
		return "", err
	}
	return resolved.String(), nil
}

// HostInfo returns runtime platform details and whether installation is enabled.
func (m *Manager) HostInfo() HostEnvironmentInfo {
	return HostEnvironmentInfo{
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		Platform:       HostPlatformKey(),
		InstallEnabled: PluginInstallEnabled(),
		InstallRoot:    m.InstallRoot(),
	}
}

// ListPackages returns all discovered plugin binaries enriched with external install provenance.
func (m *Manager) ListPackages(ctx context.Context, categoryFilter string) PackageListResponse {
	catFilter := strings.ToLower(strings.TrimSpace(categoryFilter))
	descs := m.DiscoverPlugins(ctx)
	meta := m.loadInstalledMetadata()

	pkgs := make([]PluginPackageView, 0, len(descs))
	for _, d := range descs {
		cat := string(d.Manifest.NormalizedCategory())
		if catFilter != "" && catFilter != "all" && cat != catFilter {
			continue
		}
		view := PluginPackageView{PluginDescriptor: d}
		if rec, ok := meta.Plugins[d.ID]; ok {
			cp := rec
			view.InstallMeta = &cp
			if cp.InstallMethod == "manifest_url" && strings.TrimSpace(cp.SourceURL) != "" {
				view.CanUpgrade = true
			}
		}
		pkgs = append(pkgs, view)
	}
	return PackageListResponse{
		Host:     m.HostInfo(),
		Packages: pkgs,
	}
}

// InspectURL probes a remote plugin URL to classify it as a single manifest, registry index, or direct artifact.
func (m *Manager) InspectURL(ctx context.Context, opts InstallOptions) (*InspectURLResult, error) {
	reqURL, sanitizedURL, effectiveAuth, err := extractRemoteURLAndAuth(opts.URL, opts.AuthHeader)
	if err != nil {
		return nil, err
	}
	u, err := neturl.Parse(sanitizedURL)
	if err != nil {
		return nil, err
	}
	client, err := newInstallerHTTPClient(opts.ProxyURL, 30*time.Second)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Hexgate-PluginInstaller/1.0")
	req.Header.Set("Accept", "application/json, application/octet-stream, */*")
	applyOptionalAuthHeader(req, effectiveAuth)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("访问链接失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodySnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("远端返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(bodySnippet)))
	}

	// Peek up to 4 MiB only when content looks like JSON (manifest/registry).
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	peekBuf := make([]byte, 512)
	n, readErr := io.ReadFull(resp.Body, peekBuf)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("读取远端响应失败: %w", readErr)
	}
	head := bytes.TrimSpace(peekBuf[:n])
	looksJSON := strings.Contains(ct, "json") || (len(head) > 0 && head[0] == '{')

	if looksJSON {
		rest, rErr := io.ReadAll(io.LimitReader(resp.Body, maxManifestFetchBytes-int64(n)+1))
		if rErr != nil {
			return nil, fmt.Errorf("读取清单内容失败: %w", rErr)
		}
		if int64(n)+int64(len(rest)) > maxManifestFetchBytes {
			return nil, fmt.Errorf("清单 JSON 文件过大（超过 %d MiB）", maxManifestFetchBytes>>20)
		}
		fullJSON := append(append([]byte(nil), peekBuf[:n]...), rest...)
		var probe struct {
			Schema string `json:"schema"`
		}
		if err := json.Unmarshal(fullJSON, &probe); err == nil {
			switch strings.TrimSpace(probe.Schema) {
			case PluginPackageSchemaV1:
				var mf PluginPackageManifest
				if err := json.Unmarshal(fullJSON, &mf); err != nil {
					return nil, fmt.Errorf("解析插件清单 JSON 失败: %w", err)
				}
				return m.buildManifestInspectResult(ctx, u.String(), &mf)
			case PluginRegistrySchemaV1:
				var reg PluginRegistryIndex
				if err := json.Unmarshal(fullJSON, &reg); err != nil {
					return nil, fmt.Errorf("解析插件仓库索引 JSON 失败: %w", err)
				}
				return m.buildRegistryInspectResult(ctx, u.String(), &reg)
			}
		}
		if strings.Contains(ct, "json") {
			return nil, fmt.Errorf("无法识别的 JSON 清单格式（缺少 schema: %q 或 %q）", PluginPackageSchemaV1, PluginRegistrySchemaV1)
		}
	}

	filename := filenameFromResponse(u.Path, resp.Header.Get("Content-Disposition"))
	return &InspectURLResult{
		Kind:              "artifact",
		URL:               u.String(),
		HostPlatform:      HostPlatformKey(),
		PlatformSupported: true,
		Filename:          filename,
		ContentLength:     resp.ContentLength,
	}, nil
}

func (m *Manager) buildManifestInspectResult(ctx context.Context, manifestURL string, mf *PluginPackageManifest) (*InspectURLResult, error) {
	mf.ID = NormalizePluginType(mf.ID)
	if !validPluginIDPattern.MatchString(mf.ID) {
		return nil, fmt.Errorf("清单插件 ID 非法: %q", mf.ID)
	}
	platforms := make([]string, 0, len(mf.Artifacts))
	for k := range mf.Artifacts {
		platforms = append(platforms, k)
	}
	sort.Strings(platforms)

	hostKey := HostPlatformKey()
	res := &InspectURLResult{
		Kind:               "manifest",
		URL:                manifestURL,
		HostPlatform:       hostKey,
		AvailablePlatforms: platforms,
		Manifest:           mf,
	}
	if art, ok := mf.Artifacts[hostKey]; ok && strings.TrimSpace(art.URL) != "" {
		resolvedURL, err := resolveRelativeArtifactURL(manifestURL, art.URL)
		if err != nil {
			return nil, fmt.Errorf("清单中 %s 产物链接无效: %w", hostKey, err)
		}
		art.URL = resolvedURL
		res.PlatformSupported = true
		res.MatchedArtifact = &art
	}

	existingDesc := m.findExistingDescriptor(ctx, mf.ID)
	if existingDesc != nil {
		res.Existing = true
		res.ExistingVersion = existingDesc.Manifest.Version
		res.ExistingSource = existingDesc.Source
		res.HasUpdate = mf.Version != "" && existingDesc.Manifest.Version != "" && mf.Version != existingDesc.Manifest.Version
	}
	return res, nil
}

func (m *Manager) buildRegistryInspectResult(ctx context.Context, registryURL string, reg *PluginRegistryIndex) (*InspectURLResult, error) {
	existingByID := map[string]PluginDescriptor{}
	for _, d := range m.DiscoverPlugins(ctx) {
		existingByID[d.ID] = d
	}
	for i := range reg.Plugins {
		entry := &reg.Plugins[i]
		entry.ID = NormalizePluginType(entry.ID)
		if resolved, err := resolveRelativeArtifactURL(registryURL, entry.ManifestURL); err == nil {
			entry.ManifestURL = resolved
		}
		if d, ok := existingByID[entry.ID]; ok {
			entry.Installed = true
			entry.InstalledVersion = d.Manifest.Version
			entry.InstalledSource = d.Source
			entry.HasUpdate = entry.Version != "" && d.Manifest.Version != "" && entry.Version != d.Manifest.Version
		}
	}
	return &InspectURLResult{
		Kind:              "registry",
		URL:               registryURL,
		HostPlatform:      HostPlatformKey(),
		PlatformSupported: true,
		Registry:          reg,
	}, nil
}

func (m *Manager) findExistingDescriptor(ctx context.Context, pluginID string) *PluginDescriptor {
	id := NormalizePluginType(pluginID)
	slots := m.DiscoverBinarySlots()
	slot, ok := slots[id]
	if !ok {
		return nil
	}
	desc := PluginDescriptor{
		ID:                 id,
		BinaryPath:         slot.ActivePath,
		Source:             slot.Source,
		Removable:          slot.Removable,
		HasBuiltinFallback: slot.HasBuiltinFallback,
	}
	if mf, err := m.LookupPluginManifest(ctx, id); err == nil && mf != nil {
		desc.Manifest = *mf
		desc.Running = true
	}
	return &desc
}

// InstallFromURL downloads and installs a plugin from a manifest URL, registry URL (+PluginID), or direct artifact URL.
func (m *Manager) InstallFromURL(ctx context.Context, opts InstallOptions) (*InstallResult, error) {
	if !PluginInstallEnabled() {
		return nil, fmt.Errorf("当前环境已禁用在线插件安装（HEXGATE_ALLOW_PLUGIN_INSTALL=false）")
	}
	reqURL, _, effectiveAuth, err := extractRemoteURLAndAuth(opts.URL, opts.AuthHeader)
	if err != nil {
		return nil, err
	}
	effectiveOpts := opts
	effectiveOpts.AuthHeader = effectiveAuth
	inspected, err := m.InspectURL(ctx, effectiveOpts)
	if err != nil {
		return nil, err
	}

	var downloadURL string
	var expectedSHA256 string
	var expectedPluginID string
	var sourceURL string
	installMethod := "url"

	switch inspected.Kind {
	case "registry":
		targetID := NormalizePluginType(opts.PluginID)
		if targetID == "" {
			return nil, fmt.Errorf("该链接为多插件索引，请指定要安装的 plugin_id")
		}
		var targetEntry *PluginRegistryEntry
		for i := range inspected.Registry.Plugins {
			if inspected.Registry.Plugins[i].ID == targetID {
				targetEntry = &inspected.Registry.Plugins[i]
				break
			}
		}
		if targetEntry == nil {
			return nil, fmt.Errorf("仓库索引中未找到插件: %s", targetID)
		}
		subOpts := effectiveOpts
		subOpts.URL = targetEntry.ManifestURL
		subOpts.PluginID = ""
		return m.InstallFromURL(ctx, subOpts)

	case "manifest":
		if !inspected.PlatformSupported || inspected.MatchedArtifact == nil {
			return nil, fmt.Errorf("插件「%s」不提供当前平台（%s）的构建产物，可用平台: %s",
				inspected.Manifest.ID, HostPlatformKey(), strings.Join(inspected.AvailablePlatforms, ", "))
		}
		downloadURL = inspected.MatchedArtifact.URL
		expectedSHA256 = strings.TrimSpace(inspected.MatchedArtifact.SHA256)
		if expectedSHA256 == "" {
			expectedSHA256 = strings.TrimSpace(opts.ExpectedSHA256)
		}
		expectedPluginID = inspected.Manifest.ID
		sourceURL = inspected.URL
		installMethod = "manifest_url"

	case "artifact":
		downloadURL = reqURL
		expectedSHA256 = strings.TrimSpace(opts.ExpectedSHA256)
		sourceURL = inspected.URL
		installMethod = "url"
	}

	client, err := newInstallerHTTPClient(opts.ProxyURL, 180*time.Second)
	if err != nil {
		return nil, err
	}
	dlReqURL, _, dlAuth, err := extractRemoteURLAndAuth(downloadURL, effectiveAuth)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlReqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Hexgate-PluginInstaller/1.0")
	applyOptionalAuthHeader(req, dlAuth)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载插件包失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("下载插件包失败（HTTP %d）", resp.StatusCode)
	}
	if resp.ContentLength > defaultMaxPluginUploadBytes {
		return nil, fmt.Errorf("插件包体积超过限制（最大 %d MiB）", defaultMaxPluginUploadBytes>>20)
	}

	filename := filenameFromResponse(downloadURL, resp.Header.Get("Content-Disposition"))
	installOpts := opts
	installOpts.ExpectedSHA256 = expectedSHA256
	installOpts.PluginID = expectedPluginID
	installOpts.SourceURL = sourceURL
	installOpts.InstallMethod = installMethod
	return m.InstallFromReader(ctx, resp.Body, filename, installOpts)
}

// InstallFromReader validates, probes, and atomically installs a plugin from an uploaded/downloaded byte stream.
func (m *Manager) InstallFromReader(ctx context.Context, r io.Reader, filename string, opts InstallOptions) (*InstallResult, error) {
	if !PluginInstallEnabled() {
		return nil, fmt.Errorf("当前环境已禁用在线插件安装（HEXGATE_ALLOW_PLUGIN_INSTALL=false）")
	}
	if err := m.ensureInstallDirs(); err != nil {
		return nil, err
	}

	stagingDir, err := os.MkdirTemp(filepath.Join(m.InstallRoot(), "staging"), "install-*")
	if err != nil {
		return nil, fmt.Errorf("创建暂存目录失败: %w", err)
	}
	defer os.RemoveAll(stagingDir)

	rawFilePath := filepath.Join(stagingDir, "payload.bin")
	payloadSHA, payloadSize, err := writeLimitedFileWithSHA256(rawFilePath, r, defaultMaxPluginUploadBytes)
	if err != nil {
		return nil, err
	}
	if payloadSize == 0 {
		return nil, fmt.Errorf("上传的插件文件为空")
	}

	if expected := normalizeSHA256Hex(opts.ExpectedSHA256); expected != "" {
		if !strings.EqualFold(payloadSHA, expected) {
			return nil, fmt.Errorf("SHA-256 校验失败: 期望 %s，实际 %s", expected, payloadSHA)
		}
	}

	candidateBin, err := extractOrResolveBinary(rawFilePath, filename, filepath.Join(stagingDir, "extracted"))
	if err != nil {
		return nil, err
	}

	detectedOS, detectedArch, err := ValidateBinaryForCurrentPlatform(candidateBin)
	if err != nil {
		return nil, err
	}
	if detectedOS != runtime.GOOS || detectedArch != runtime.GOARCH {
		return nil, fmt.Errorf("插件架构不匹配：检测到 %s/%s，当前运行环境为 %s/%s", detectedOS, detectedArch, runtime.GOOS, runtime.GOARCH)
	}

	binSHA, binSize, err := fileSHA256AndSize(candidateBin)
	if err != nil {
		return nil, err
	}

	manifest, err := m.ProbeBinary(ctx, candidateBin)
	if err != nil {
		return nil, err
	}
	pluginID := NormalizePluginType(manifest.ID)
	if !validPluginIDPattern.MatchString(pluginID) {
		return nil, fmt.Errorf("插件 Manifest 返回的 ID 非法: %q（仅允许小写字母、数字、-、_）", manifest.ID)
	}
	if opts.PluginID != "" && NormalizePluginType(opts.PluginID) != pluginID {
		return nil, fmt.Errorf("插件 ID 与清单声明不一致: 清单为 %q，二进制实际返回 %q", opts.PluginID, pluginID)
	}

	category := manifest.NormalizedCategory()
	subdir, prefix := categoryTargetSubdirAndPrefix(category)
	targetDir := filepath.Join(m.InstallRoot(), subdir)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建插件目录失败: %w", err)
	}
	binaryName := prefix + pluginID
	targetPath := filepath.Join(targetDir, binaryName)

	m.installMu.Lock()
	defer m.installMu.Unlock()

	slots := m.DiscoverBinarySlots()
	existingSlot, hasExisting := slots[pluginID]
	var prevVersion string
	if hasExisting {
		if existingMF, mfErr := m.LookupPluginManifest(ctx, pluginID); mfErr == nil && existingMF != nil {
			prevVersion = existingMF.Version
		}
		if !opts.AllowOverwrite {
			return nil, &PluginConflictError{
				PluginID:        pluginID,
				ExistingVersion: prevVersion,
				IncomingVersion: manifest.Version,
				ExistingSource:  existingSlot.Source,
			}
		}
	}

	// Stop existing running process before replacing binary.
	_ = m.StopPlugin(ctx, pluginID)

	// Remove any stale external binary of the same plugin ID in another category dir if category changed.
	if hasExisting && existingSlot.ExternalPath != "" && existingSlot.ExternalPath != targetPath {
		_ = os.Remove(existingSlot.ExternalPath)
	}

	tmpTarget := targetPath + ".tmp"
	if err := copyFileAtomicStage(candidateBin, tmpTarget, 0o755); err != nil {
		return nil, fmt.Errorf("写入插件二进制失败: %w", err)
	}

	backupPath := ""
	if _, statErr := os.Stat(targetPath); statErr == nil {
		backupPath = targetPath + ".bak"
		_ = os.Remove(backupPath)
		if err := os.Rename(targetPath, backupPath); err != nil {
			_ = os.Remove(tmpTarget)
			return nil, fmt.Errorf("备份旧版插件失败: %w", err)
		}
	}

	if err := os.Rename(tmpTarget, targetPath); err != nil {
		_ = os.Remove(tmpTarget)
		if backupPath != "" {
			_ = os.Rename(backupPath, targetPath)
		}
		return nil, fmt.Errorf("替换插件二进制失败: %w", err)
	}

	// Launch installed binary and verify live manifest; rollback on failure.
	liveManifest, startErr := m.ReloadPlugin(ctx, pluginID)
	if startErr != nil {
		_ = os.Remove(targetPath)
		if backupPath != "" {
			_ = os.Rename(backupPath, targetPath)
			_, _ = m.ReloadPlugin(ctx, pluginID)
		}
		return nil, fmt.Errorf("新插件启动失败并已自动回滚: %w", startErr)
	}
	if backupPath != "" {
		_ = os.Remove(backupPath)
	}

	nowStr := time.Now().Format(time.RFC3339)
	installMethod := strings.TrimSpace(opts.InstallMethod)
	if installMethod == "" {
		installMethod = "upload"
	}

	meta := m.loadInstalledMetadata()
	installedAt := nowStr
	if prev, ok := meta.Plugins[pluginID]; ok && strings.TrimSpace(prev.InstalledAt) != "" {
		installedAt = prev.InstalledAt
	}
	rec := InstalledPluginRecord{
		ID:            pluginID,
		Category:      string(liveManifest.NormalizedCategory()),
		DisplayName:   liveManifest.DisplayName,
		Version:       liveManifest.Version,
		APIVersion:    liveManifest.APIVersion,
		BinaryName:    binaryName,
		BinaryPath:    targetPath,
		SHA256:        binSHA,
		Size:          binSize,
		InstallMethod: installMethod,
		SourceURL:     strings.TrimSpace(opts.SourceURL),
		InstalledAt:   installedAt,
		UpdatedAt:     nowStr,
	}
	meta.Plugins[pluginID] = rec
	if err := m.saveInstalledMetadata(meta); err != nil {
		m.logf("保存插件安装元数据失败 [%s]: %v", pluginID, err)
	}

	newSlots := m.DiscoverBinarySlots()
	slot := newSlots[pluginID]
	view := PluginPackageView{
		PluginDescriptor: PluginDescriptor{
			ID:                 pluginID,
			Running:            true,
			BinaryPath:         targetPath,
			Source:             slot.Source,
			Removable:          slot.Removable,
			HasBuiltinFallback: slot.HasBuiltinFallback,
			Manifest:           manifestVal(liveManifest),
		},
		InstallMeta: &rec,
		CanUpgrade:  rec.InstallMethod == "manifest_url" && rec.SourceURL != "",
	}
	if cli := m.runningClient(pluginID); cli != nil {
		view.SocketPath = cli.SocketPath()
	}

	m.logf("外置插件「%s」（%s v%s）已安装就绪，方式：%s", liveManifest.DisplayName, pluginID, liveManifest.Version, installMethod)
	return &InstallResult{
		OK:              true,
		Package:         view,
		Replaced:        hasExisting,
		PreviousVersion: prevVersion,
	}, nil
}

// CheckUpdate checks a manifest-installed external plugin for a newer remote version.
func (m *Manager) CheckUpdate(ctx context.Context, pluginID, authHeader, proxyURL string) (*CheckUpdateResult, error) {
	id := NormalizePluginType(pluginID)
	meta := m.loadInstalledMetadata()
	rec, ok := meta.Plugins[id]
	if !ok || rec.InstallMethod != "manifest_url" || strings.TrimSpace(rec.SourceURL) == "" {
		return nil, fmt.Errorf("插件「%s」不是通过清单链接安装，无法自动检查更新", id)
	}
	inspected, err := m.InspectURL(ctx, InstallOptions{
		URL:        rec.SourceURL,
		AuthHeader: authHeader,
		ProxyURL:   proxyURL,
	})
	if err != nil {
		return nil, err
	}
	if inspected.Kind != "manifest" || inspected.Manifest == nil {
		return nil, fmt.Errorf("来源链接不再返回有效的插件清单 JSON")
	}
	currentVer := rec.Version
	if mf, err := m.LookupPluginManifest(ctx, id); err == nil && mf != nil && mf.Version != "" {
		currentVer = mf.Version
	}
	latestVer := inspected.Manifest.Version
	return &CheckUpdateResult{
		PluginID:       id,
		CurrentVersion: currentVer,
		LatestVersion:  latestVer,
		HasUpdate:      latestVer != "" && currentVer != "" && latestVer != currentVer,
		ReleasedAt:     inspected.Manifest.ReleasedAt,
		SourceURL:      rec.SourceURL,
		PlatformOK:     inspected.PlatformSupported,
	}, nil
}

// UpgradeFromManifest upgrades a manifest-installed external plugin in place.
func (m *Manager) UpgradeFromManifest(ctx context.Context, pluginID, authHeader, proxyURL string) (*InstallResult, error) {
	id := NormalizePluginType(pluginID)
	meta := m.loadInstalledMetadata()
	rec, ok := meta.Plugins[id]
	if !ok || rec.InstallMethod != "manifest_url" || strings.TrimSpace(rec.SourceURL) == "" {
		return nil, fmt.Errorf("插件「%s」不是通过清单链接安装，无法一键升级", id)
	}
	return m.InstallFromURL(ctx, InstallOptions{
		URL:            rec.SourceURL,
		AuthHeader:     authHeader,
		ProxyURL:       proxyURL,
		AllowOverwrite: true,
	})
}

// UninstallPlugin removes an externally installed plugin binary and optionally cleans its state dir.
// If a built-in binary of the same ID exists, UninstallPlugin automatically reloads the built-in version.
func (m *Manager) UninstallPlugin(ctx context.Context, pluginID string, removeState bool) (*UninstallResult, error) {
	if !PluginInstallEnabled() {
		return nil, fmt.Errorf("当前环境已禁用在线插件管理（HEXGATE_ALLOW_PLUGIN_INSTALL=false）")
	}
	id := NormalizePluginType(pluginID)
	if id == "" {
		return nil, fmt.Errorf("插件 ID 不能为空")
	}

	m.installMu.Lock()
	defer m.installMu.Unlock()

	slots := m.DiscoverBinarySlots()
	slot, ok := slots[id]
	if !ok || slot.ExternalPath == "" || !slot.Removable {
		return nil, fmt.Errorf("插件「%s」为内置插件或不存在外置安装包，无法卸载", id)
	}

	_ = m.StopPlugin(ctx, id)

	if err := os.Remove(slot.ExternalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("删除外置插件文件失败: %w", err)
	}

	meta := m.loadInstalledMetadata()
	delete(meta.Plugins, id)
	if err := m.saveInstalledMetadata(meta); err != nil {
		m.logf("更新插件元数据失败 [%s]: %v", id, err)
	}

	removedState := false
	if removeState && strings.TrimSpace(m.StateDir()) != "" {
		stateTarget := filepath.Join(m.StateDir(), id)
		if err := os.RemoveAll(stateTarget); err == nil {
			removedState = true
		}
	}

	fallbackBuiltin := false
	if slot.HasBuiltinFallback {
		fallbackBuiltin = true
		_, _ = m.ReloadPlugin(ctx, id)
	}

	m.logf("已卸载外置插件「%s」（回退内置：%v，清理状态：%v）", id, fallbackBuiltin, removedState)
	return &UninstallResult{
		OK:              true,
		DeletedID:       id,
		FallbackBuiltin: fallbackBuiltin,
		RemovedState:    removedState,
	}, nil
}

// ValidateBinaryForCurrentPlatform inspects ELF / Mach-O / PE binary headers to verify OS and CPU architecture.
func ValidateBinaryForCurrentPlatform(binPath string) (detectedOS, detectedArch string, err error) {
	if ef, eErr := elf.Open(binPath); eErr == nil {
		defer ef.Close()
		switch ef.Machine {
		case elf.EM_X86_64:
			return "linux", "amd64", nil
		case elf.EM_AARCH64:
			return "linux", "arm64", nil
		case elf.EM_386:
			return "linux", "386", nil
		case elf.EM_ARM:
			return "linux", "arm", nil
		default:
			return "linux", strings.ToLower(ef.Machine.String()), nil
		}
	}

	if fat, fErr := macho.OpenFat(binPath); fErr == nil {
		defer fat.Close()
		var foundArches []string
		for _, arch := range fat.Arches {
			a := machoCPUToGoArch(arch.Cpu)
			if a == runtime.GOARCH && runtime.GOOS == "darwin" {
				return "darwin", a, nil
			}
			foundArches = append(foundArches, a)
		}
		if len(foundArches) > 0 {
			return "darwin", strings.Join(foundArches, "+"), nil
		}
	}

	if mf, mErr := macho.Open(binPath); mErr == nil {
		defer mf.Close()
		return "darwin", machoCPUToGoArch(mf.Cpu), nil
	}

	if pf, pErr := pe.Open(binPath); pErr == nil {
		defer pf.Close()
		switch pf.Machine {
		case pe.IMAGE_FILE_MACHINE_AMD64:
			return "windows", "amd64", nil
		case pe.IMAGE_FILE_MACHINE_ARM64:
			return "windows", "arm64", nil
		case pe.IMAGE_FILE_MACHINE_I386:
			return "windows", "386", nil
		default:
			return "windows", fmt.Sprintf("0x%x", pf.Machine), nil
		}
	}

	return "", "", fmt.Errorf("上传的文件不是有效的可执行插件二进制（未识别为 ELF / Mach-O / PE 格式）")
}

func machoCPUToGoArch(cpu macho.Cpu) string {
	switch cpu {
	case macho.CpuAmd64:
		return "amd64"
	case macho.CpuArm64:
		return "arm64"
	case macho.Cpu386:
		return "386"
	case macho.CpuArm:
		return "arm"
	default:
		return strings.ToLower(cpu.String())
	}
}

func extractOrResolveBinary(payloadPath, originalName, extractDir string) (string, error) {
	f, err := os.Open(payloadPath)
	if err != nil {
		return "", err
	}
	var magic [4]byte
	n, _ := io.ReadFull(f, magic[:])
	_ = f.Close()

	lowerName := strings.ToLower(strings.TrimSpace(originalName))
	isGzip := n >= 2 && magic[0] == 0x1f && magic[1] == 0x8b
	isZip := n >= 4 && magic[0] == 'P' && magic[1] == 'K' && magic[2] == 0x03 && magic[3] == 0x04

	if isGzip || strings.HasSuffix(lowerName, ".tar.gz") || strings.HasSuffix(lowerName, ".tgz") {
		if err := extractTarGzSafe(payloadPath, extractDir); err != nil {
			return "", err
		}
		return pickExtractedPluginBinary(extractDir)
	}
	if isZip || strings.HasSuffix(lowerName, ".zip") {
		if err := extractZipSafe(payloadPath, extractDir); err != nil {
			return "", err
		}
		return pickExtractedPluginBinary(extractDir)
	}
	return payloadPath, nil
}

func extractTarGzSafe(archivePath, destDir string) error {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("解压 tar.gz 失败: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var totalWritten int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("读取 tar.gz 条目失败: %w", err)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		rel, err := sanitizeArchiveMemberPath(hdr.Name)
		if err != nil {
			return err
		}
		if isIgnoredArchiveEntry(rel) {
			continue
		}
		target := filepath.Join(destDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		remaining := defaultMaxPluginExtractBytes - totalWritten
		if remaining <= 0 {
			return fmt.Errorf("插件压缩包解压后体积超过限制（%d MiB）", defaultMaxPluginExtractBytes>>20)
		}
		written, err := writeLimitedFile(target, tr, remaining, 0o755)
		if err != nil {
			return err
		}
		totalWritten += written
	}
	return nil
}

func extractZipSafe(archivePath, destDir string) error {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("打开 zip 压缩包失败: %w", err)
	}
	defer zr.Close()

	var totalWritten int64
	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() {
			continue
		}
		if zf.Mode()&os.ModeSymlink != 0 {
			continue
		}
		rel, err := sanitizeArchiveMemberPath(zf.Name)
		if err != nil {
			return err
		}
		if isIgnoredArchiveEntry(rel) {
			continue
		}
		target := filepath.Join(destDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		remaining := defaultMaxPluginExtractBytes - totalWritten
		if remaining <= 0 {
			return fmt.Errorf("插件压缩包解压后体积超过限制（%d MiB）", defaultMaxPluginExtractBytes>>20)
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		written, wErr := writeLimitedFile(target, rc, remaining, 0o755)
		_ = rc.Close()
		if wErr != nil {
			return wErr
		}
		totalWritten += written
	}
	return nil
}

func sanitizeArchiveMemberPath(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) || strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("压缩包包含非法路径字符: %q", raw)
	}
	trimmed := strings.TrimPrefix(strings.TrimSpace(raw), "./")
	if strings.HasPrefix(trimmed, "/") {
		return "", fmt.Errorf("压缩包包含绝对路径条目: %q", raw)
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == "" || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("压缩包包含越界路径条目: %q", raw)
	}
	return cleaned, nil
}

func isIgnoredArchiveEntry(rel string) bool {
	base := path.Base(rel)
	if strings.HasPrefix(rel, "__MACOSX/") || strings.HasPrefix(base, "._") || base == ".DS_Store" {
		return true
	}
	return false
}

func pickExtractedPluginBinary(extractDir string) (string, error) {
	var preferred []string
	var candidates []string
	_ = filepath.WalkDir(extractDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		base := d.Name()
		lower := strings.ToLower(base)
		if strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".txt") ||
			strings.HasSuffix(lower, ".json") || strings.HasSuffix(lower, ".yaml") ||
			strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".sha256") ||
			strings.HasSuffix(lower, ".sig") {
			return nil
		}
		for _, prefix := range pluginBinaryPrefixes {
			if strings.HasPrefix(base, prefix) {
				preferred = append(preferred, p)
				return nil
			}
		}
		if _, _, binErr := ValidateBinaryForCurrentPlatform(p); binErr == nil {
			candidates = append(candidates, p)
		}
		return nil
	})
	if len(preferred) == 1 {
		return preferred[0], nil
	}
	if len(preferred) > 1 {
		sort.Strings(preferred)
		return preferred[0], nil
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	if len(candidates) > 1 {
		return "", fmt.Errorf("压缩包内包含多个可执行文件，请仅打包单个插件二进制")
	}
	return "", fmt.Errorf("压缩包内未找到有效的可执行插件二进制文件")
}

func writeLimitedFileWithSHA256(dstPath string, r io.Reader, maxBytes int64) (string, int64, error) {
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()
	limited := io.LimitReader(r, maxBytes+1)
	n, err := io.Copy(io.MultiWriter(f, h), limited)
	if err != nil {
		return "", 0, err
	}
	if n > maxBytes {
		return "", 0, fmt.Errorf("插件文件大小超过上限（最大 %d MiB）", maxBytes>>20)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func writeLimitedFile(dstPath string, r io.Reader, maxBytes int64, mode os.FileMode) (int64, error) {
	f, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	n, err := io.Copy(f, io.LimitReader(r, maxBytes+1))
	if err != nil {
		return 0, err
	}
	if n > maxBytes {
		return 0, fmt.Errorf("插件解压大小超过上限")
	}
	return n, nil
}

func copyFileAtomicStage(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Chmod(mode); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

func fileSHA256AndSize(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func normalizeSHA256Hex(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	s = strings.TrimPrefix(s, "sha256:")
	return strings.TrimSpace(s)
}

func filenameFromResponse(urlPath, contentDisposition string) string {
	if cd := strings.TrimSpace(contentDisposition); cd != "" {
		for _, part := range strings.Split(cd, ";") {
			part = strings.TrimSpace(part)
			if strings.HasPrefix(strings.ToLower(part), "filename=") {
				name := strings.Trim(strings.TrimSpace(part[len("filename="):]), `"'`)
				if name != "" {
					return filepath.Base(name)
				}
			}
		}
	}
	if u, err := neturl.Parse(urlPath); err == nil && u.Path != "" {
		base := path.Base(u.Path)
		if base != "" && base != "/" && base != "." {
			return base
		}
	}
	return "plugin.bin"
}
