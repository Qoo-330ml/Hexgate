package main

import (
	"context"
	"embed"
	"io/fs"
	"mime"
	"path"
	"strings"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

//go:embed ui/*
var embeddedUIFS embed.FS

// ReadUIAsset serves embedded static UI assets for Hexgate's sandboxed plugin iframe.
func (p *Dian115Plugin) ReadUIAsset(_ context.Context, assetPath string) (*vfsplugin.UIAsset, error) {
	cleaned, err := vfsplugin.SanitizeUIAssetPath(assetPath, "index.html")
	if err != nil {
		return nil, err
	}
	data, err := fs.ReadFile(embeddedUIFS, "ui/"+cleaned)
	if err != nil {
		return nil, vfsplugin.NewError(vfsplugin.ErrCodeNotFound, "ui asset not found: %s", cleaned)
	}
	ct := mime.TypeByExtension(strings.ToLower(path.Ext(cleaned)))
	if ct == "" {
		switch strings.ToLower(path.Ext(cleaned)) {
		case ".html", ".htm":
			ct = "text/html; charset=utf-8"
		case ".js", ".mjs":
			ct = "application/javascript; charset=utf-8"
		case ".css":
			ct = "text/css; charset=utf-8"
		case ".svg":
			ct = "image/svg+xml"
		default:
			ct = "application/octet-stream"
		}
	}
	return &vfsplugin.UIAsset{
		ContentType: ct,
		Data:        data,
	}, nil
}
