package main

import (
	"context"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

func TestDian115ReadUIAsset(t *testing.T) {
	p := &Dian115Plugin{}

	// Verify interface implementation
	var _ vfsplugin.UIAssetProvider = p

	asset, err := p.ReadUIAsset(context.Background(), "")
	if err != nil {
		t.Fatalf("ReadUIAsset default failed: %v", err)
	}
	if !strings.HasPrefix(asset.ContentType, "text/html") {
		t.Fatalf("unexpected content-type: %q", asset.ContentType)
	}
	if !strings.Contains(string(asset.Data), "hexgate-plugin-bridge") {
		t.Fatalf("expected embedded ui to include bridge channel")
	}

	if _, err := p.ReadUIAsset(context.Background(), "../main.go"); err == nil {
		t.Fatalf("expected traversal path to be rejected")
	}
	if _, err := p.ReadUIAsset(context.Background(), "missing.js"); err == nil {
		t.Fatalf("expected missing asset to return error")
	}
}
