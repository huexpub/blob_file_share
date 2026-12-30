package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/huexpub/blob_file_share/internal/config"
	"github.com/huexpub/blob_file_share/internal/server"
	"github.com/huexpub/blob_file_share/internal/service"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	switch os.Args[1] {
	case "serve":
		os.Exit(cmdServe(os.Args[2:]))
	case "purge":
		os.Exit(cmdPurge())
	case "info":
		os.Exit(cmdInfo())
	case "healthcheck":
		os.Exit(cmdHealthcheck())
	case "-h", "--help", "help":
		printUsage()
		os.Exit(0)
	default:
		fmt.Fprintf(os.Stderr, "未知子命令: %s\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println("bfs - 阅后即焚快传与 OpenAPI 服务 (Go)")
	fmt.Println()
	fmt.Println("用法:")
	fmt.Println("  bfs serve [--host 0.0.0.0] [--port 8000] [--data-dir ./data]")
	fmt.Println("  bfs purge        清理过期与已焚毁的记录")
	fmt.Println("  bfs info         查看配置与统计")
	fmt.Println("  bfs healthcheck  容器探活（检查 /api/healthz）")
}

func cmdServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	host := fs.String("host", "", "监听地址")
	port := fs.Int("port", 0, "监听端口")
	dataDir := fs.String("data-dir", "", "数据目录")
	_ = fs.String("log-level", "info", "日志级别（保留兼容）")
	_ = fs.Parse(args)

	settings, err := config.FromEnv()
	if err != nil {
		log.Fatalf("配置错误: %v", err)
	}
	if *host != "" {
		settings.Host = *host
	}
	if *port > 0 {
		settings.Port = *port
	}
	if *dataDir != "" {
		settings.DataDir = *dataDir
	}

	app, err := server.NewApp(settings, nil)
	if err != nil {
		log.Fatalf("初始化服务失败: %v", err)
	}
	defer app.Close()
	app.StartJanitor()

	addr := fmt.Sprintf("%s:%d", settings.Host, settings.Port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	log.Printf("BFS (Go %s) listening on http://%s%s", server.Version, addr, settings.Prefix())
	log.Printf("OpenAPI Docs: http://%s%s/docs", addr, settings.APIPrefix())
	if settings.GitHubReady() {
		log.Printf("GitHub OAuth Callback: %s", settings.ExternalURL("http://"+addr, settings.OAuthCallbackPath()))
	}
	if settings.GiteaReady() {
		log.Printf("Gitea OAuth Callback: %s", settings.ExternalURL("http://"+addr, settings.GiteaCallbackPath()))
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
		close(errCh)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		if err != nil {
			log.Printf("服务异常退出: %v", err)
			return 1
		}
	case sig := <-sigCh:
		log.Printf("收到信号 %v，正在优雅关闭...", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
	return 0
}

func cmdPurge() int {
	settings, err := config.FromEnv()
	if err != nil {
		log.Fatalf("配置错误: %v", err)
	}
	svc, err := service.New(settings, nil)
	if err != nil {
		log.Fatalf("初始化失败: %v", err)
	}
	defer svc.Close()
	res, err := svc.Purge(0)
	if err != nil {
		log.Fatalf("清理失败: %v", err)
	}
	out, _ := json.Marshal(res)
	fmt.Println(string(out))
	return 0
}

func cmdInfo() int {
	settings, err := config.FromEnv()
	if err != nil {
		log.Fatalf("配置错误: %v", err)
	}
	svc, err := service.New(settings, nil)
	if err != nil {
		log.Fatalf("初始化失败: %v", err)
	}
	defer svc.Close()

	var total, alive, burned int64
	var totalBytes int64
	_ = svc.DB.SQL().QueryRow(`
		SELECT
			COUNT(*) AS total,
			COALESCE(SUM(CASE WHEN burned_at IS NULL THEN 1 ELSE 0 END), 0) AS alive,
			COALESCE(SUM(CASE WHEN burned_at IS NOT NULL THEN 1 ELSE 0 END), 0) AS burned,
			COALESCE(SUM(size), 0) AS bytes
		FROM shares
	`).Scan(&total, &alive, &burned, &totalBytes)

	info := map[string]any{
		"data_dir":      settings.DataDir,
		"db":            settings.DBPath(),
		"shares_total":  total,
		"shares_alive":  alive,
		"shares_burned": burned,
		"bytes":         totalBytes,
		"limits": map[string]any{
			"max_file_mb":   settings.MaxFileBytes / (1024 * 1024),
			"max_text_kb":   settings.MaxTextBytes / 1024,
			"max_ttl_hours": settings.MaxTTLHours,
			"max_reads":     settings.MaxReadsLimit,
		},
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(info)
	return 0
}

func cmdHealthcheck() int {
	port := strings.TrimSpace(os.Getenv("BFS_PORT"))
	if port == "" {
		port = "8000"
	}
	prefix := strings.Trim(strings.TrimSpace(os.Getenv("BFS_PATH_PREFIX")), "/")
	path := "/api/healthz"
	if prefix != "" {
		path = "/" + prefix + path
	}
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck failed: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck HTTP %d\n", resp.StatusCode)
		return 1
	}
	return 0
}
