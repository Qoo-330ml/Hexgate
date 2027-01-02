package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/hexpoolserver"
)

func main() {
	var (
		addr                    = flag.String("addr", envOrDefault("HEXPOOL_ADDR", ":8484"), "HTTP listen address")
		dbPath                  = flag.String("db", envOrDefault("HEXPOOL_DB", "/data/hexpool.db"), "SQLite database file path")
		adminToken              = flag.String("admin-token", strings.TrimSpace(os.Getenv("HEXPOOL_ADMIN_TOKEN")), "Optional API Admin Token (header X-Admin-Token / Bearer)")
		adminUser               = flag.String("admin-user", envOrDefault("HEXPOOL_ADMIN_USER", "admin"), "Admin console username")
		adminPass               = flag.String("admin-pass", strings.TrimSpace(os.Getenv("HEXPOOL_ADMIN_PASS")), "Initial admin console password (auto-generated on first boot if empty)")
		resetPass               = flag.Bool("reset-admin-pass", envBool("HEXPOOL_RESET_ADMIN_PASS"), "Reset stored admin password from --admin-pass / HEXPOOL_ADMIN_PASS")
		checkInterval           = flag.Duration("node-check-interval", envDuration("HEXPOOL_NODE_CHECK_INTERVAL", hexpoolserver.DefaultNodeCheckInterval), "Periodic node online check interval (e.g. 30m)")
		minUploadResources      = flag.Int("min-upload-resources", envInt("HEXPOOL_MIN_UPLOAD_RESOURCES", hexpoolserver.DefaultMinUploadedResources), "Minimum uploaded resources required to request challenge assistance (<= 0 disables)")
		tmdbAPIKey              = flag.String("tmdb-api-key", strings.TrimSpace(os.Getenv("HEXPOOL_TMDB_API_KEY")), "Optional TMDB API key or Read Access Token for admin poster wall")
		tmdbAPIBase             = flag.String("tmdb-api-base", strings.TrimSpace(os.Getenv("HEXPOOL_TMDB_API_BASE")), "Optional TMDB API base URL (default https://api.themoviedb.org/3)")
		tmdbImageBase           = flag.String("tmdb-image-base", strings.TrimSpace(os.Getenv("HEXPOOL_TMDB_IMAGE_BASE")), "Optional TMDB image base URL or proxy (default https://image.tmdb.org/t/p/w342)")
		tmdbProxy               = flag.String("tmdb-proxy", strings.TrimSpace(os.Getenv("HEXPOOL_TMDB_PROXY")), "Optional HTTP/SOCKS5 proxy URL for TMDB metadata fetches")
		ffprobePublicStats      = flag.Bool("ffprobe-public-stats", envBool("HEXPOOL_FFPROBE_PUBLIC_STATS"), "Allow unauthenticated GET /hexpool/v1/ffprobe/stats")
		ffprobeAllowPendingRead = flag.Bool("ffprobe-allow-pending-read", envBool("HEXPOOL_FFPROBE_ALLOW_PENDING_READ"), "Allow pending nodes with token to read /hexpool/v1/ffprobe/lookup and batch-lookup")
	)
	flag.Parse()

	token := strings.TrimSpace(*adminToken)
	if token == "" {
		buf := make([]byte, 16)
		_, _ = rand.Read(buf)
		token = "hpadmin_" + hex.EncodeToString(buf)
		log.Printf("[HexPool] HEXPOOL_ADMIN_TOKEN 未设置，已生成本次运行临时 API Token: %s", token)
	}

	minUploadsOpt := *minUploadResources
	if minUploadsOpt <= 0 {
		minUploadsOpt = -1
	}

	gw, err := hexpoolserver.NewServer(hexpoolserver.Options{
		DBPath:                  *dbPath,
		AdminToken:              token,
		AdminUsername:           *adminUser,
		AdminPassword:           *adminPass,
		ResetAdminPassword:      *resetPass,
		NodeCheckInterval:       *checkInterval,
		MinUploadedResources:    minUploadsOpt,
		TMDBAPIKey:              *tmdbAPIKey,
		TMDBAPIBase:             *tmdbAPIBase,
		TMDBImageBase:           *tmdbImageBase,
		TMDBProxy:               *tmdbProxy,
		FFProbePublicStats:      *ffprobePublicStats,
		FFProbeAllowPendingRead: *ffprobeAllowPendingRead,
	})
	if err != nil {
		log.Fatalf("[HexPool] 初始化网关失败: %v", err)
	}
	defer gw.Close()

	if genPass := gw.GeneratedAdminPassword(); genPass != "" {
		log.Printf("[HexPool] 首次初始化管理员账号: username=%s password=%s （请尽快在 /admin 登录后修改密码）", *adminUser, genPass)
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           gw.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-sigCtx.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	minUploadsDesc := strconv.Itoa(*minUploadResources)
	if *minUploadResources <= 0 {
		minUploadsDesc = "关闭"
	}
	log.Printf("[HexPool] 私密网关已启动在 %s (DB: %s，节点在线检测周期: %s，请求协助最低上传门槛: %s，根路径隐藏，管理登录入口: /admin)", *addr, *dbPath, *checkInterval, minUploadsDesc)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("[HexPool] 启动失败: %v", err)
	}
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		log.Printf("[HexPool] 环境变量 %s=%q 解析失败，使用默认值 %s", key, v, def)
		return def
	}
	return d
}

func envInt(key string, def int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Printf("[HexPool] 环境变量 %s=%q 解析失败，使用默认值 %d", key, v, def)
		return def
	}
	return n
}

func envBool(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
