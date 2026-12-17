package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/buildinfo"
	"github.com/CosmoGao/115deck/internal/config"
	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/lock"
	"github.com/CosmoGao/115deck/internal/module"
	"github.com/CosmoGao/115deck/internal/server"
	"github.com/CosmoGao/115deck/web"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "healthcheck":
			os.Exit(runHealthcheck())
		case "version":
			info := buildinfo.Current()
			fmt.Printf("115deck %s (commit=%s, built=%s, go=%s)\n", info.Version, info.Commit, info.BuildDate, info.GoVersion)
			return
		}
	}

	if err := runServer(); err != nil {
		fmt.Fprintf(os.Stderr, "115deck fatal: %v\n", err)
		os.Exit(1)
	}
}

func runHealthcheck() int {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck config error: %v\n", err)
		return 1
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(cfg.HealthcheckURL())
	if err != nil {
		fmt.Fprintf(os.Stderr, "healthcheck request failed: %v\n", err)
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "healthcheck unexpected status: %d\n", resp.StatusCode)
		return 1
	}
	return 0
}

func runServer() error {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	logger := newLogger(cfg.LogLevel)
	info := buildinfo.Current()

	// 1. 进程级独占锁：严禁多个实例共享同一 /data 目录（防并发刷新作废滚动令牌）。
	fileLock, err := lock.Acquire(cfg.LockPath())
	if err != nil {
		return err
	}
	defer func() {
		if relErr := fileLock.Release(); relErr != nil {
			logger.Error("failed to release flock", "error", relErr)
		}
	}()

	// 2. 主密钥加载或原子生成（0600 权限）并初始化 AES-256-GCM 凭证加密库。
	masterKey, err := crypto.LoadOrGenerateMasterKey(cfg.MasterKey, cfg.MasterKeyPath())
	if err != nil {
		return fmt.Errorf("initialize master key: %w", err)
	}
	if _, err := crypto.NewVault(masterKey); err != nil {
		return fmt.Errorf("initialize crypto vault: %w", err)
	}

	// 3. 打开 SQLite WAL 数据库并执行编号前向迁移。
	ctx := context.Background()
	database, err := db.Open(ctx, cfg.DBPath())
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() {
		if closeErr := database.Close(); closeErr != nil {
			logger.Error("failed to close database", "error", closeErr)
		}
	}()

	if err := database.Migrate(ctx); err != nil {
		return fmt.Errorf("run database migrations: %w", err)
	}

	// 4. 初始化内网轻量管理员认证服务（可选通过环境变量首次引导）。
	authSvc := authweb.NewService(database, cfg.AllowInsecureHTTP)
	if err := authSvc.EnsureBootstrapAdmin(ctx, cfg.AdminUser, cfg.AdminPassword); err != nil {
		return fmt.Errorf("bootstrap initial admin: %w", err)
	}

	// 5. 组装模块注册表、进程内事件总线与内嵌前端静态资源。
	registry := module.NewRegistry()
	eventBus := events.NewMemoryBus()
	staticFS, err := web.DistFS()
	if err != nil {
		return fmt.Errorf("load embedded frontend fs: %w", err)
	}

	srv := server.New(server.Options{
		Config:   cfg,
		DB:       database,
		Lock:     fileLock,
		Auth:     authSvc,
		Registry: registry,
		Events:   eventBus,
		StaticFS: staticFS,
		Logger:   logger,
	})

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("115deck server starting",
			"version", info.Version,
			"listen_addr", cfg.ListenAddr,
			"data_dir", cfg.DataDir,
			"allow_insecure_http", cfg.AllowInsecureHTTP,
		)
		if serveErr := httpServer.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	select {
	case serveErr := <-errCh:
		return serveErr
	case <-sigCtx.Done():
		logger.Info("shutdown signal received, draining connections")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		if shutdownErr := httpServer.Shutdown(shutdownCtx); shutdownErr != nil {
			return fmt.Errorf("graceful shutdown failed: %w", shutdownErr)
		}
		return <-errCh
	}
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}
