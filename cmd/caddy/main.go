package main

import (
	caddycmd "github.com/caddyserver/caddy/v2/cmd"

	// 核心 HTTP 模块：route、respond、site log 指令
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp"

	// 反向代理：reverse_proxy 指令
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp/reverseproxy"

	// header_up/down 指令（被 reverse_proxy 子指令使用）
	_ "github.com/caddyserver/caddy/v2/modules/caddyhttp/headers"

	// TLS 管理（Caddy 自动 HTTPS 必需）
	_ "github.com/caddyserver/caddy/v2/modules/caddytls"

	// 标准会话票证密钥（TLS 必需）
	_ "github.com/caddyserver/caddy/v2/modules/caddytls/standardstek"

	// 文件存储后端
	_ "github.com/caddyserver/caddy/v2/modules/filestorage"

	// 日志配置模块
	_ "github.com/caddyserver/caddy/v2/modules/logging"

	// 自定义 redir302 插件
	_ "github.com/Qoo-330ml/Hexgate/plugins"
)

func main() {
	caddycmd.Main()
}
