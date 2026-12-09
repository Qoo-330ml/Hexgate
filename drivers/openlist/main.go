package main

import (
	"context"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type openlistPlugin struct{}

func (openlistPlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          string(vfsplugin.KindOpenList),
		DisplayName: "OpenList / AList",
		Version:     "0.1.0",
		APIVersion:  vfsplugin.APIVersion,
		Capabilities: []vfsplugin.Capability{
			vfsplugin.CapVFSRead,
			vfsplugin.CapVFSWrite,
			vfsplugin.CapTreeExport,
			vfsplugin.CapSearch,
			vfsplugin.CapUploadStream,
			vfsplugin.CapStreamResolve,
		},
		DefaultPolicy: &vfsplugin.HostPolicyDefaults{
			APIQPS:        0,
			DownloadQPS:   0,
			MaxConcurrent: 0,
		},
		ConfigSchema: vfsplugin.SchemaForm{
			Fields: []vfsplugin.SchemaField{
				{Key: "base_url", Label: "服务地址 Base URL", Type: "url", Required: true, Placeholder: "http://127.0.0.1:5244"},
				{Key: "root_path", Label: "远程根路径 Root Path", Type: "text", Default: "/", Placeholder: "/"},
				{Key: "token", Label: "API Token（优先于账密）", Type: "password", Placeholder: "可选静态令牌", Help: "推荐优先使用长期 Token；未填时使用用户名密码登录"},
				{Key: "username", Label: "用户名（若用 Token 可留空）", Type: "text", Placeholder: "username"},
				{Key: "password", Label: "密码", Type: "password", Placeholder: "••••••••"},
				{Key: "stream_mode", Label: "播放模式", Type: "select", Default: "auto", Options: []string{"auto", "redirect", "proxy"}},
				{Key: "insecure_tls", Label: "跳过 TLS 证书校验", Type: "boolean", Default: false},
			},
		},
	}
}

func (openlistPlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	return NewDriver(Config{
		Name:        cfg.Name,
		BaseURL:     cfg.BaseURL,
		RootPath:    cfg.RootPath,
		Username:    cfg.Username,
		Password:    cfg.Password,
		Token:       cfg.Token,
		StreamMode:  cfg.StreamMode,
		InsecureTLS: cfg.InsecureTLS,
	})
}

func main() {
	vfsplugin.ServeCLI(openlistPlugin{})
}
