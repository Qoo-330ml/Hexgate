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
		ConfigSchema: vfsplugin.SchemaForm{
			Fields: []vfsplugin.SchemaField{
				{Key: "base_url", Label: "服务地址", Type: "url", Required: true, Placeholder: "https://example.com/dav"},
				{Key: "root_path", Label: "根路径", Type: "text", Default: "/", Placeholder: "/"},
				{Key: "username", Label: "用户名", Type: "text"},
				{Key: "password", Label: "密码", Type: "password"},
				{Key: "token", Label: "Bearer Token", Type: "password", Help: "可选，填写后优先使用 Bearer 鉴权"},
				{Key: "stream_mode", Label: "播放模式", Type: "select", Default: "proxy", Options: []string{"proxy", "redirect"}},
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
