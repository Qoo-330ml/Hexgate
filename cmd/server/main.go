package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/Qoo-330ml/Hexgate/internal/server"
)

var (
	AppVersion = "0.0.69"
	BuildTime  = "unknown"
	CommitHash = "unknown"
)

func main() {
	generateCaddyfile := flag.Bool("generate-caddyfile", false, "生成 Caddyfile 后退出")
	configPath := flag.String("config", "data/config.yaml", "配置文件路径")
	outPath := flag.String("out", "", "输出 Caddyfile 路径")
	logDir := flag.String("log-dir", "", "日志目录")
	flag.Parse()

	if *generateCaddyfile {
		if err := server.EnsureCaddyfile(server.CaddyfileOptions{
			ConfigPath: *configPath,
			OutputPath: *outPath,
			LogDir:     *logDir,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "生成 Caddyfile 失败: %v\n", err)
			os.Exit(1)
		}
		if *outPath != "" {
			fmt.Printf("Caddyfile 已生成: %s\n", *outPath)
		} else {
			fmt.Println("Caddyfile 已生成")
		}
		return
	}

	server.Run(server.Options{
		Version:    AppVersion,
		BuildTime:  BuildTime,
		CommitHash: CommitHash,
	})
}
