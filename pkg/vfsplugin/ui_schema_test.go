package vfsplugin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type uiTestPlugin struct {
	assets map[string]*UIAsset
}

func (p *uiTestPlugin) Manifest() Manifest {
	return Manifest{
		ID:          "ui-demo",
		DisplayName: "UI Demo",
		Version:     "1.0.0",
		APIVersion:  APIVersion,
		SettingsSchema: &SettingsSchema{
			Version: 1,
			Sections: []SettingsSection{
				{
					ID:    "auth",
					Title: "认证配置",
					Fields: []SchemaField{
						{Key: "api_key", Label: "API Key", Type: "password", Secret: true, Required: true},
						{Key: "library_ids", Label: "媒体库", Type: "multiselect", OptionsAction: "form_options"},
					},
				},
			},
		},
		UIEntry: &PluginUIEntry{
			Enabled:     true,
			Title:       "插件面板",
			EntryPath:   "index.html",
			Permissions: []string{"config:read", "config:write", "notify"},
		},
	}
}

func (p *uiTestPlugin) BuildInstance(_ context.Context, _ InstanceConfig) (Instance, error) {
	return nil, NewError(ErrCodeUnsupported, "not needed")
}

func (p *uiTestPlugin) GetFormOptions(_ context.Context, req FormOptionsRequest) (*FormOptionsResponse, error) {
	return &FormOptionsResponse{
		OK:       true,
		FieldKey: req.FieldKey,
		Options: []SchemaOption{
			{Label: "电影库", Value: "lib-movies", Description: "4K REMUX"},
			{Label: "剧集库", Value: "lib-shows"},
		},
	}, nil
}

func (p *uiTestPlugin) ReadUIAsset(_ context.Context, assetPath string) (*UIAsset, error) {
	asset, ok := p.assets[assetPath]
	if !ok {
		return nil, NewError(ErrCodeNotFound, "missing asset: %s", assetPath)
	}
	return asset, nil
}

func TestSanitizeUIAssetPath(t *testing.T) {
	got, err := SanitizeUIAssetPath("", "index.html")
	if err != nil || got != "index.html" {
		t.Fatalf("expected default index.html, got %q err=%v", got, err)
	}
	got, err = SanitizeUIAssetPath("/assets/app.js", "index.html")
	if err != nil || got != "assets/app.js" {
		t.Fatalf("expected assets/app.js, got %q err=%v", got, err)
	}
	badCases := []string{
		"../secret.txt",
		"assets/../../etc/passwd",
		"a\\b.js",
		".env",
		"assets/.git/config",
		"bad\x00name.html",
	}
	for _, tc := range badCases {
		if _, err := SanitizeUIAssetPath(tc, "index.html"); err == nil {
			t.Fatalf("expected error for unsafe path %q", tc)
		}
	}
}

func TestManifestSchemaAndUIRPCRoundTrip(t *testing.T) {
	plug := &uiTestPlugin{
		assets: map[string]*UIAsset{
			"index.html": {ContentType: "text/html; charset=utf-8", Data: []byte("<html><body>ok</body></html>")},
		},
	}
	m := plug.Manifest()
	if !m.HasUIEntry() {
		t.Fatalf("expected HasUIEntry=true")
	}
	secrets := m.SecretFieldKeys()
	if !secrets["api_key"] {
		t.Fatalf("expected api_key in SecretFieldKeys, got %+v", secrets)
	}
	eff := m.EffectiveSettingsSchema()
	if len(eff.Sections) != 1 || len(eff.Sections[0].Fields) != 2 {
		t.Fatalf("unexpected effective schema: %+v", eff)
	}

	// Legacy ConfigSchema fallback
	legacy := Manifest{
		ID: "legacy",
		ConfigSchema: SchemaForm{
			Fields: []SchemaField{{Key: "token", Label: "Token", Type: "password"}},
		},
	}
	if !legacy.SecretFieldKeys()["token"] {
		t.Fatalf("expected legacy password field in SecretFieldKeys")
	}
	if len(legacy.EffectiveSettingsSchema().Sections) != 1 {
		t.Fatalf("expected legacy schema fallback section")
	}

	sock := filepath.Join("/tmp", fmt.Sprintf("hg-ui-rpc-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.Remove(sock) })
	ln, srv, err := StartUDS(sock, plug)
	if err != nil {
		t.Fatalf("StartUDS failed: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cli := NewClient(sock)
	defer cli.Close()

	ctx := context.Background()
	gotManifest, err := cli.Manifest(ctx)
	if err != nil || gotManifest.SettingsSchema == nil || gotManifest.UIEntry == nil {
		t.Fatalf("Manifest roundtrip failed: m=%+v err=%v", gotManifest, err)
	}

	opts, err := cli.GetFormOptions(ctx, FormOptionsRequest{FieldKey: "library_ids"})
	if err != nil || !opts.OK || len(opts.Options) != 2 || opts.Options[0].Value != "lib-movies" {
		t.Fatalf("GetFormOptions failed: resp=%+v err=%v", opts, err)
	}

	asset, err := cli.FetchUIAsset(ctx, "index.html")
	if err != nil || string(asset.Data) != "<html><body>ok</body></html>" {
		t.Fatalf("FetchUIAsset failed: asset=%+v err=%v", asset, err)
	}
	if _, err := cli.FetchUIAsset(ctx, "../etc/passwd"); err == nil {
		t.Fatalf("expected path traversal rejection")
	}
}
