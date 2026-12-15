package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/ptadapter"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const driverCustomScript = "custom_script"

func customAdapterDirs(stateDir string) []string {
	var dirs []string
	if sd := strings.TrimSpace(stateDir); sd != "" {
		dirs = append(dirs, filepath.Join(sd, "custom-adapters"))
		dirs = append(dirs, filepath.Join(filepath.Dir(sd), "custom-adapters"))
	}
	dirs = append(dirs, filepath.Join("data", "custom-adapters"))
	return dirs
}

func loadCustomAdapterPackage(adapterID, stateDir, inlineJSON string) (*ptadapter.AdapterPackage, map[string]string, error) {
	if strings.TrimSpace(inlineJSON) != "" {
		pkg, err := ptadapter.ParsePackageJSON([]byte(inlineJSON))
		if err != nil {
			return nil, nil, err
		}
		return pkg, nil, nil
	}
	id := strings.ToLower(strings.TrimSpace(adapterID))
	if id == "" {
		return nil, nil, fmt.Errorf("custom_script 驱动需要指定 site_id 或 custom_adapter_id")
	}
	for _, dir := range customAdapterDirs(stateDir) {
		pkgPath := filepath.Join(dir, id+".json")
		raw, err := os.ReadFile(pkgPath)
		if err != nil {
			continue
		}
		pkg, parseErr := ptadapter.ParsePackageJSON(raw)
		if parseErr != nil {
			return nil, nil, fmt.Errorf("解析自定义适配包 %s 失败: %w", pkgPath, parseErr)
		}
		var settings map[string]string
		settingsPath := filepath.Join(dir, id+".settings.json")
		if sRaw, sErr := os.ReadFile(settingsPath); sErr == nil && len(sRaw) > 0 {
			_ = json.Unmarshal(sRaw, &settings)
		}
		return pkg, settings, nil
	}
	return nil, nil, fmt.Errorf("未找到已启用的自定义脚本适配包 %q（请先在「自定义脚本适配」导入并启用）", id)
}

func (p *ptInstance) customScriptOpts() ptadapter.RuntimeOptions {
	settings := make(map[string]string, len(p.customSettings)+1)
	for k, v := range p.customSettings {
		settings[k] = v
	}
	if p.passkey != "" && settings["passkey"] == "" {
		settings["passkey"] = p.passkey
	}
	return ptadapter.RuntimeOptions{
		BaseURL: p.baseURL,
		Credentials: ptadapter.AdapterCredentials{
			Cookie:        p.cookie,
			Authorization: p.authorization,
			APIKey:        p.apiKey,
			Passkey:       p.passkey,
			RSSURL:        p.rssURL,
			UserAgent:     p.userAgent,
			Settings:      settings,
		},
		HTTPClient: p.client,
		Timeout:    ptadapter.DefaultExecTimeout,
	}
}

func (p *ptInstance) convertAdapterItems(items []ptadapter.AdapterItem) []vfsplugin.SourceItem {
	out := make([]vfsplugin.SourceItem, 0, len(items))
	provider := p.siteCfg.ID
	if provider == "" && p.customAdapter != nil {
		provider = p.customAdapter.ID
	}
	for _, it := range items {
		title := strings.TrimSpace(it.Title)
		if title == "" {
			continue
		}
		kind := "torrent"
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(it.DownloadURL)), "magnet:?") {
			kind = "magnet"
		}
		var pubUnix int64
		if ts := strings.TrimSpace(it.PublishTime); ts != "" {
			for _, layout := range []string{time.RFC3339, time.RFC1123Z, time.RFC1123, "2006-01-02 15:04:05"} {
				if parsed, err := time.Parse(layout, ts); err == nil {
					pubUnix = parsed.Unix()
					break
				}
			}
		}
		seeders := it.Seeders
		leechers := it.Leechers
		factor := it.FreeFactor
		if it.Free && factor == 0 {
			factor = 0
		} else if !it.Free && factor == 0 {
			factor = 1
		}
		hr := it.HR
		out = append(out, vfsplugin.SourceItem{
			ExternalID:     strings.TrimSpace(it.TorrentID),
			SourceKind:     kind,
			Provider:       provider,
			Category:       strings.TrimSpace(it.Category),
			Title:          title,
			Subtitle:       strings.TrimSpace(it.Subtitle),
			DetailURL:      strings.TrimSpace(it.PageURL),
			DownloadURL:    strings.TrimSpace(it.DownloadURL),
			IMDbID:         strings.TrimSpace(it.IMDbID),
			SizeBytes:      it.SizeBytes,
			Seeders:        &seeders,
			Leechers:       &leechers,
			PublishedAt:    pubUnix,
			DownloadFactor: &factor,
			HitAndRun:      &hr,
		})
	}
	return out
}

func (p *ptInstance) searchCustomScript(ctx context.Context, req vfsplugin.SourceSearchRequest) (*vfsplugin.SourceItemsResponse, error) {
	if p.customAdapter == nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "自定义脚本适配包未加载")
	}
	op := "search"
	if !p.customAdapter.SupportsOperation("search") {
		if p.customAdapter.SupportsOperation("latest") {
			op = "latest"
		} else {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "适配包 %s 未实现 search 操作", p.customAdapter.ID)
		}
	}
	items, err := ptadapter.ExecuteItems(ctx, p.customAdapter, op, ptadapter.ExecutionInput{
		Query:     req.Query,
		IMDbID:    req.IMDbID,
		TMDBID:    req.TMDBID,
		MediaType: req.Kind,
		Page:      1,
		MaxPages:  2,
		Limit:     req.Limit,
	}, p.customScriptOpts())
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "脚本站点 %s 搜索失败: %v", p.customAdapter.ID, err)
	}
	return &vfsplugin.SourceItemsResponse{Items: p.convertAdapterItems(items)}, nil
}

func (p *ptInstance) feedCustomScript(ctx context.Context, req vfsplugin.SourceFeedRequest) (*vfsplugin.SourceItemsResponse, error) {
	if p.customAdapter == nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "自定义脚本适配包未加载")
	}
	var op string
	mode := p.effectiveFeedMode()
	switch {
	case mode == "rss_only" && p.customAdapter.SupportsOperation("rss"):
		op = "rss"
	case mode == "web_only" && p.customAdapter.SupportsOperation("latest"):
		op = "latest"
	case strings.TrimSpace(p.rssURL) != "" && p.customAdapter.SupportsOperation("rss"):
		op = "rss"
	case p.customAdapter.SupportsOperation("latest"):
		op = "latest"
	case p.customAdapter.SupportsOperation("rss"):
		op = "rss"
	default:
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "适配包 %s 未实现 latest 或 rss 操作", p.customAdapter.ID)
	}
	items, err := ptadapter.ExecuteItems(ctx, p.customAdapter, op, ptadapter.ExecutionInput{
		Page:     1,
		MaxPages: 1,
		Limit:    req.Limit,
	}, p.customScriptOpts())
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "脚本站点 %s 巡检失败: %v", p.customAdapter.ID, err)
	}
	return &vfsplugin.SourceItemsResponse{Items: p.convertAdapterItems(items)}, nil
}

func (p *ptInstance) payloadCustomScript(ctx context.Context, req vfsplugin.SourcePayloadRequest) (*vfsplugin.SourcePayloadResponse, error) {
	if p.customAdapter == nil || !p.customAdapter.SupportsOperation("download") {
		return nil, nil
	}
	res, err := ptadapter.ExecuteDownload(ctx, p.customAdapter, ptadapter.ExecutionInput{
		TorrentID:   strings.TrimSpace(req.ExternalID),
		DownloadURL: strings.TrimSpace(req.DownloadURL),
	}, p.customScriptOpts())
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeInternal, "脚本站点 %s 下载种子失败: %v", p.customAdapter.ID, err)
	}
	if b64 := strings.TrimSpace(res.TorrentBase64); b64 != "" {
		raw, decErr := base64.StdEncoding.DecodeString(b64)
		if decErr != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "脚本返回的 torrent_base64 解码失败: %v", decErr)
		}
		meta, parseErr := vfsplugin.ParseTorrentMeta(raw)
		if parseErr != nil {
			return nil, vfsplugin.NewError(vfsplugin.ErrCodeBadRequest, "脚本返回的种子 Bencode 校验失败: %v", parseErr)
		}
		fileName := strings.TrimSpace(res.FileName)
		if fileName == "" {
			fileName = meta.Name
		}
		return &vfsplugin.SourcePayloadResponse{
			Kind:       "torrent",
			PayloadB64: b64,
			InfoHash:   meta.InfoHash,
			FileName:   fileName,
			SizeBytes:  meta.TotalSize,
		}, nil
	}
	if dl := strings.TrimSpace(res.DownloadURL); dl != "" && strings.HasPrefix(strings.ToLower(dl), "magnet:?") {
		return &vfsplugin.SourcePayloadResponse{
			Kind:     "magnet",
			Magnet:   dl,
			InfoHash: vfsplugin.ExtractMagnetInfoHash(dl),
		}, nil
	}
	return nil, nil
}
