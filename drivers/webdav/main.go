package main

import (
	"context"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type webdavPlugin struct{}

func (webdavPlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          string(vfsplugin.KindWebDAV),
		DisplayName: "WebDAV",
		Version:     "0.1.0",
		APIVersion:  vfsplugin.APIVersion,
		Capabilities: []vfsplugin.Capability{
			vfsplugin.CapVFSRead,
			vfsplugin.CapVFSWrite,
			vfsplugin.CapTreeExport,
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
				{Key: "base_url", Label: "服务地址 Base URL", Type: "url", Required: true, Placeholder: "https://example.com/dav"},
				{Key: "root_path", Label: "远程根路径 Root Path", Type: "text", Default: "/", Placeholder: "/"},
				{Key: "username", Label: "用户名", Type: "text", Placeholder: "username"},
				{Key: "password", Label: "密码", Type: "password", Placeholder: "••••••••"},
				{Key: "token", Label: "Bearer Token（可选）", Type: "password", Placeholder: "可选静态令牌", Help: "填写后优先使用 Bearer 鉴权"},
				{Key: "stream_mode", Label: "播放模式", Type: "select", Default: "auto", Options: []string{"auto", "redirect", "proxy"}},
				{Key: "insecure_tls", Label: "跳过 TLS 证书校验", Type: "boolean", Default: false},
			},
		},
	}
}

func (webdavPlugin) BuildInstance(_ context.Context, cfg vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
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
	vfsplugin.ServeCLI(webdavPlugin{})
}
