package pluginhost

import (
	"context"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

// LookupPluginManifest returns the live Manifest for pluginID (starting or attaching to its UDS client).
func (m *Manager) LookupPluginManifest(ctx context.Context, pluginID string) (*vfsplugin.Manifest, error) {
	if m == nil {
		m = Default()
	}
	id := NormalizePluginType(pluginID)
	if id == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "插件 ID 不能为空")
	}
	client, err := m.EnsureClient(ctx, id)
	if err != nil {
		return nil, err
	}
	manifest, err := m.getOrFetchManifest(ctx, id, client)
	if err != nil {
		return nil, err
	}
	return manifest, nil
}

// ResolveUIAsset loads a static UI asset for pluginID, checking UDS UIAssetProvider first and
// falling back to a verified static directory under the plugin binary or state directory.
func (m *Manager) ResolveUIAsset(ctx context.Context, pluginID, rawAssetPath string) (*vfsplugin.UIAsset, error) {
	if m == nil {
		m = Default()
	}
	id := NormalizePluginType(pluginID)
	if id == "" {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "插件 ID 不能为空")
	}
	client, err := m.EnsureClient(ctx, id)
	if err != nil {
		return nil, err
	}
	manifest, err := m.getOrFetchManifest(ctx, id, client)
	if err != nil {
		return nil, err
	}
	if manifest == nil || !manifest.HasUIEntry() {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "插件 %s 未声明 UI 入口", id)
	}

	cleanPath, err := vfsplugin.SanitizeUIAssetPath(rawAssetPath, manifest.UIEntry.EntryPath)
	if err != nil {
		return nil, err
	}

	// 1. Prefer UDS UIAssetProvider (supports //go:embed UI bundles inside single-binary plugins).
	asset, rpcErr := client.FetchUIAsset(ctx, cleanPath)
	if rpcErr == nil && asset != nil {
		if strings.TrimSpace(asset.ContentType) == "" {
			asset.ContentType = detectUIAssetContentType(cleanPath, asset.Data)
		}
		return asset, nil
	}
	// If the plugin explicitly returned BadRequest (e.g. oversized) or NotFound when no StaticDir exists, propagate.
	staticDir := strings.TrimSpace(manifest.UIEntry.StaticDir)
	if staticDir == "" {
		return nil, rpcErr
	}

	// 2. Fallback to safe filesystem static directory declared in manifest.UIEntry.StaticDir.
	return m.readStaticUIAssetFromDisk(id, staticDir, cleanPath)
}

func (m *Manager) readStaticUIAssetFromDisk(pluginID, declaredStaticDir, cleanAssetPath string) (*vfsplugin.UIAsset, error) {
	cleanStaticDir, err := vfsplugin.SanitizeUIAssetPath(declaredStaticDir, "")
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "非法插件静态资源目录")
	}

	var candidateRoots []string
	m.mu.Lock()
	if proc := m.procs[pluginID]; proc != nil && strings.TrimSpace(proc.binaryPath) != "" {
		candidateRoots = append(candidateRoots, filepath.Join(filepath.Dir(proc.binaryPath), filepath.FromSlash(cleanStaticDir)))
	}
	if strings.TrimSpace(m.stateDir) != "" {
		candidateRoots = append(candidateRoots, filepath.Join(m.stateDir, pluginID, filepath.FromSlash(cleanStaticDir)))
	}
	m.mu.Unlock()
	if bin := m.findBinary(pluginID); bin != "" {
		candidateRoots = append(candidateRoots, filepath.Join(filepath.Dir(bin), filepath.FromSlash(cleanStaticDir)))
	}

	for _, root := range candidateRoots {
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		info, err := os.Stat(realRoot)
		if err != nil || !info.IsDir() {
			continue
		}
		target := filepath.Join(realRoot, filepath.FromSlash(cleanAssetPath))
		realTarget, err := filepath.EvalSymlinks(target)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(realRoot, realTarget)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeRiskBlocked, "拒绝越界访问插件静态资源")
		}
		fInfo, err := os.Stat(realTarget)
		if err != nil || fInfo.IsDir() {
			continue
		}
		if fInfo.Size() > vfsplugin.MaxUIAssetBytes {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "插件静态资源超过大小限制 (%d bytes)", vfsplugin.MaxUIAssetBytes)
		}
		data, err := os.ReadFile(realTarget)
		if err != nil {
			return nil, fmt.Errorf("读取插件静态资源失败: %w", err)
		}
		return &vfsplugin.UIAsset{
			ContentType: detectUIAssetContentType(cleanAssetPath, data),
			Data:        data,
		}, nil
	}
	return nil, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "未找到插件静态资源: %s", cleanAssetPath)
}

func detectUIAssetContentType(assetPath string, data []byte) string {
	ext := strings.ToLower(filepath.Ext(assetPath))
	switch ext {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".woff2":
		return "font/woff2"
	case ".woff":
		return "font/woff"
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return http.DetectContentType(data)
}
