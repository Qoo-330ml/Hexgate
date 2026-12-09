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
	"strings"
	"syscall"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/hexpoolserver"
)

func main() {
	var (
		addr       = flag.String("addr", envOrDefault("HEXPOOL_ADDR", ":8484"), "HTTP listen address")
		dbPath     = flag.String("db", envOrDefault("HEXPOOL_DB", "/data/hexpool.db"), "SQLite database file path")
		adminToken = flag.String("admin-token", strings.TrimSpace(os.Getenv("HEXPOOL_ADMIN_TOKEN")), "Admin console token (auto-generated if empty)")
	)
	flag.Parse()

	token := strings.TrimSpace(*adminToken)
	if token == "" {
		buf := make([]byte, 16)
		_, _ = rand.Read(buf)
		token = "hpadmin_" + hex.EncodeToString(buf)
		log.Printf("[HexPool] HEXPOOL_ADMIN_TOKEN 未设置，已生成本次运行临时管理员 Token: %s", token)
	}

	gw, err := hexpoolserver.NewServer(hexpoolserver.Options{
		DBPath:     *dbPath,
		AdminToken: token,
	})
	if err != nil {
		log.Fatalf("[HexPool] 初始化网关失败: %v", err)
	}
	defer gw.Close()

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

	log.Printf("[HexPool] 私密网关已启动在 %s (DB: %s，管理后台: http://127.0.0.1%s/admin)", *addr, *dbPath, *addr)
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
