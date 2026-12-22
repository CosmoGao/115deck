package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/buildinfo"
	"github.com/CosmoGao/115deck/internal/cli"
	"github.com/CosmoGao/115deck/internal/config"
	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/download"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/insights/compare"
	"github.com/CosmoGao/115deck/internal/insights/naming"
	"github.com/CosmoGao/115deck/internal/insights/snapshot"
	"github.com/CosmoGao/115deck/internal/insights/storage"
	"github.com/CosmoGao/115deck/internal/lock"
	"github.com/CosmoGao/115deck/internal/mcp"
	"github.com/CosmoGao/115deck/internal/module"
	downloadmod "github.com/CosmoGao/115deck/internal/modules/download"
	fileopsmod "github.com/CosmoGao/115deck/internal/modules/fileops"
	insightsmod "github.com/CosmoGao/115deck/internal/modules/insights"
	"github.com/CosmoGao/115deck/internal/modules/notify"
	offlinemod "github.com/CosmoGao/115deck/internal/modules/offline"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/offline"
	"github.com/CosmoGao/115deck/internal/provider/cookie"
	"github.com/CosmoGao/115deck/internal/provider/openapi"
	"github.com/CosmoGao/115deck/internal/risk"
	"github.com/CosmoGao/115deck/internal/server"
	"github.com/CosmoGao/115deck/internal/server/fileopsapi"
	"github.com/CosmoGao/115deck/internal/transfer"
	"github.com/CosmoGao/115deck/web"
)

func main() {
	if len(os.Args) <= 1 {
		if err := runServer(); err != nil {
			fmt.Fprintf(os.Stderr, "115deck fatal: %v\n", err)
			os.Exit(1)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	code := cli.Run(ctx, os.Args[1:], cli.IO{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Getenv: os.Getenv,
		ServeFunc: func() error {
			stop()
			return runServer()
		},
		HealthcheckFunc: runHealthcheck,
	})
	if code != 0 {
		os.Exit(code)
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
	vault, err := crypto.NewVault(masterKey)
	if err != nil {
		return fmt.Errorf("initialize crypto vault: %w", err)
	}

	// 3. 打开 SQLite WAL 数据库并执行编号前向迁移。
	appCtx, cancelApp := context.WithCancel(context.Background())
	defer cancelApp()

	database, err := db.Open(appCtx, cfg.DBPath())
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() {
		if closeErr := database.Close(); closeErr != nil {
			logger.Error("failed to close database", "error", closeErr)
		}
	}()

	if err := database.Migrate(appCtx); err != nil {
		return fmt.Errorf("run database migrations: %w", err)
	}

	// 4. 初始化内网轻量管理员认证服务（可选通过环境变量首次引导）。
	authSvc := authweb.NewService(database, cfg.AllowInsecureHTTP)
	if err := authSvc.EnsureBootstrapAdmin(appCtx, cfg.AdminUser, cfg.AdminPassword); err != nil {
		return fmt.Errorf("bootstrap initial admin: %w", err)
	}

	// 5. 加载持久化全局风控阈值与事件总线。
	globalSettings, err := server.LoadGlobalSettings(appCtx, database)
	if err != nil {
		return fmt.Errorf("load global settings: %w", err)
	}
	eventBus := events.NewMemoryBus()

	var accountMgr *accounts.Manager
	riskGuard := risk.NewGuard(risk.Config{
		RequestsPerSecond: globalSettings.RiskRequestsPerSecond,
		Burst:             globalSettings.RiskBurst,
		FileInterval:      time.Duration(globalSettings.DefaultFileIntervalMS) * time.Millisecond,
		FileJitter:        time.Duration(globalSettings.DefaultJitterMS) * time.Millisecond,
		EventBus:          eventBus,
		OnStateChange: func(state risk.AccountState) {
			if accountMgr != nil {
				accountMgr.HandleRiskStateChange(state)
			}
		},
	})

	// 6. 组装双模认证守护（OpenAPI PKCE + refresh_token 四重锁控 + 独立端扫码 Cookie）与账号运行时。
	authStore := auth.NewStore(database, vault, cfg.DataDir)
	openAPIAuthClient := openapi.NewClient(openapi.Config{})
	tokenManager := auth.NewTokenManager(auth.TokenManagerConfig{
		Store:     authStore,
		Refresher: openAPIAuthClient,
		FileLock:  fileLock,
		EventBus:  eventBus,
	})
	pkceManager := auth.NewPKCEManager(openAPIAuthClient, tokenManager, auth.DefaultPKCESessionTTL, nil)

	cookieAuthClient := cookie.NewClient(cookie.Config{})
	cookieManager := auth.NewCookieManager(auth.CookieManagerConfig{
		Store:      authStore,
		AuthClient: cookieAuthClient,
		EventBus:   eventBus,
	})

	accountMgr = accounts.NewManager(accounts.ManagerConfig{
		DB:            database,
		Vault:         vault,
		AuthStore:     authStore,
		TokenManager:  tokenManager,
		PKCEManager:   pkceManager,
		CookieManager: cookieManager,
		RiskGuard:     riskGuard,
		EventBus:      eventBus,
	})
	if err := accountMgr.Start(appCtx); err != nil {
		return fmt.Errorf("start account manager: %w", err)
	}

	// 7. 组装并注册 DeckModule：通知告警模块（notify）与单向增量同步模块（sync）。
	registry := module.NewRegistry()

	notifySvc := notify.NewService(notify.ServiceConfig{
		DB:       database,
		Vault:    vault,
		EventBus: eventBus,
	})
	notifySvc.Start(appCtx)
	notifyMod := notify.NewModule(notifySvc)
	if err := registry.Register(notifyMod); err != nil {
		return fmt.Errorf("register notify module: %w", err)
	}

	checkpointStore := transfer.NewSQLiteCheckpointStore(database)
	ossUploader := transfer.NewOSSUploader(transfer.WithCheckpointStore(checkpointStore))
	scanner := syncmod.NewScanner(syncmod.ScannerConfig{
		DB:                        database,
		CheckpointStore:           checkpointStore,
		EventBus:                  eventBus,
		SmallFileDensityThreshold: globalSettings.SmallFileDensityThreshold,
	})
	executor := syncmod.NewExecutor(syncmod.ExecutorConfig{
		DB:              database,
		Accounts:        accountMgr,
		Scanner:         scanner,
		Uploader:        ossUploader,
		CheckpointStore: checkpointStore,
		EventBus:        eventBus,
	})
	scheduler := syncmod.NewScheduler(syncmod.SchedulerConfig{
		DB:              database,
		Executor:        executor,
		CheckpointStore: checkpointStore,
		EventBus:        eventBus,
	})
	recovery, err := scheduler.Start(appCtx)
	if err != nil {
		return fmt.Errorf("start sync scheduler: %w", err)
	}
	if recovery != nil && (recovery.RecoveredRuns > 0 || recovery.ResetUploading > 0 || recovery.ExpiredCheckpoints > 0) {
		logger.Warn("sync startup recovery completed",
			"recovered_runs", recovery.RecoveredRuns,
			"reset_uploading_files", recovery.ResetUploading,
			"expired_checkpoints_cleaned", recovery.ExpiredCheckpoints,
		)
	}
	syncModule := syncmod.NewModule(scheduler)
	if err := registry.Register(syncModule); err != nil {
		return fmt.Errorf("register sync module: %w", err)
	}

	snapshotSvc := snapshot.NewService(snapshot.ServiceConfig{
		DB:       database,
		Accounts: accountMgr,
		EventBus: eventBus,
	})
	compareSvc := compare.NewService(compare.ServiceConfig{
		DB:       database,
		EventBus: eventBus,
	})
	namingSvc := naming.NewService(naming.ServiceConfig{
		DB:       database,
		EventBus: eventBus,
	})
	storageSvc := storage.NewService(storage.ServiceConfig{
		DB: database,
	})
	insightsModule := insightsmod.NewModule(insightsmod.Config{
		DB:        database,
		Accounts:  accountMgr,
		Snapshots: snapshotSvc,
		Compares:  compareSvc,
		Naming:    namingSvc,
		Storage:   storageSvc,
		EventBus:  eventBus,
	})
	insightsRecovery, err := insightsModule.Start(appCtx)
	if err != nil {
		scheduler.Stop(context.Background())
		return fmt.Errorf("start insights module: %w", err)
	}
	if insightsRecovery != nil && insightsRecovery.Total() > 0 {
		logger.Warn("insights startup recovery completed",
			"recovered_snapshots", insightsRecovery.RecoveredSnapshots,
			"recovered_compares", insightsRecovery.RecoveredCompares,
			"recovered_naming_audits", insightsRecovery.RecoveredNamingAudits,
			"recovered_patrol_runs", insightsRecovery.RecoveredPatrolRuns,
		)
	}
	if err := registry.Register(insightsModule); err != nil {
		insightsModule.Stop(context.Background())
		scheduler.Stop(context.Background())
		return fmt.Errorf("register insights module: %w", err)
	}

	downloadSvc := download.NewService(download.ServiceConfig{
		DB:          database,
		Accounts:    accountMgr,
		EventBus:    eventBus,
		DownloadDir: cfg.DownloadDir,
		DataDir:     cfg.DataDir,
	})
	downloadMod := downloadmod.NewModule(downloadSvc)
	dlRecovery, err := downloadMod.Start(appCtx)
	if err != nil {
		insightsModule.Stop(context.Background())
		scheduler.Stop(context.Background())
		return fmt.Errorf("start download module: %w", err)
	}
	if dlRecovery != nil && (dlRecovery.RecoveredTasks > 0 || dlRecovery.ResetItems > 0) {
		logger.Warn("download startup recovery completed",
			"recovered_tasks", dlRecovery.RecoveredTasks,
			"reset_items", dlRecovery.ResetItems,
		)
	}
	if err := registry.Register(downloadMod); err != nil {
		downloadMod.Stop(context.Background())
		insightsModule.Stop(context.Background())
		scheduler.Stop(context.Background())
		return fmt.Errorf("register download module: %w", err)
	}

	offlineSvc := offline.NewService(offline.ServiceConfig{
		DB:       database,
		Accounts: accountMgr,
		EventBus: eventBus,
	})
	offlineMod := offlinemod.NewModule(offlineSvc)
	if err := offlineMod.Start(appCtx); err != nil {
		downloadMod.Stop(context.Background())
		insightsModule.Stop(context.Background())
		scheduler.Stop(context.Background())
		return fmt.Errorf("start offline module: %w", err)
	}
	if err := registry.Register(offlineMod); err != nil {
		offlineMod.Stop(context.Background())
		downloadMod.Stop(context.Background())
		insightsModule.Stop(context.Background())
		scheduler.Stop(context.Background())
		return fmt.Errorf("register offline module: %w", err)
	}

	fileOpsSvc := fileops.NewService(fileops.ServiceConfig{
		DB: database, Accounts: accountMgr, EventBus: eventBus, Enabled: cfg.EnableCloudFileOps,
	})
	fileOpsMod := fileopsmod.NewModule(fileOpsSvc, fileopsapi.ActorFromContext)
	if err := fileOpsMod.Start(appCtx); err != nil {
		offlineMod.Stop(context.Background())
		downloadMod.Stop(context.Background())
		insightsModule.Stop(context.Background())
		scheduler.Stop(context.Background())
		return fmt.Errorf("start fileops module: %w", err)
	}
	if err := registry.Register(fileOpsMod); err != nil {
		fileOpsMod.Stop(context.Background())
		offlineMod.Stop(context.Background())
		downloadMod.Stop(context.Background())
		insightsModule.Stop(context.Background())
		scheduler.Stop(context.Background())
		return fmt.Errorf("register fileops module: %w", err)
	}

	mcpServer := mcp.NewServer(mcp.Dependencies{
		Config:    cfg,
		DB:        database,
		Lock:      fileLock,
		Registry:  registry,
		Accounts:  accountMgr,
		Sync:      scheduler,
		Insights:  insightsModule.Patrol(),
		Snapshots: snapshotSvc,
		Compares:  compareSvc,
		Naming:    namingSvc,
		Storage:   storageSvc,
		Download:  downloadSvc,
		Offline:   offlineSvc,
		FileOps:   fileOpsSvc,
	})

	// 8. 装配内嵌前端静态资源与 HTTP 服务。
	staticFS, err := web.DistFS()
	if err != nil {
		fileOpsMod.Stop(context.Background())
		downloadMod.Stop(context.Background())
		offlineMod.Stop(context.Background())
		insightsModule.Stop(context.Background())
		scheduler.Stop(context.Background())
		return fmt.Errorf("load embedded frontend fs: %w", err)
	}

	srv := server.New(server.Options{
		Config:             cfg,
		DB:                 database,
		Lock:               fileLock,
		Auth:               authSvc,
		Accounts:           accountMgr,
		RiskGuard:          riskGuard,
		Registry:           registry,
		Events:             eventBus,
		Download:           downloadSvc,
		Offline:            offlineSvc,
		FileOps:            fileOpsSvc,
		MCP:                mcpServer,
		StaticFS:           staticFS,
		Logger:             logger,
		ShutdownCtx:        appCtx,
		OnDensityThreshold: scheduler.UpdateSmallFileDensityThreshold,
	})

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		BaseContext:       func(net.Listener) context.Context { return appCtx },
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
		cancelApp()
		fileOpsMod.Stop(context.Background())
		downloadMod.Stop(context.Background())
		offlineMod.Stop(context.Background())
		insightsModule.Stop(context.Background())
		scheduler.Stop(context.Background())
		return serveErr
	case <-sigCtx.Done():
		logger.Info("shutdown signal received, draining connections and background workers")
		cancelApp()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		fileOpsMod.Stop(shutdownCtx)
		downloadMod.Stop(shutdownCtx)
		offlineMod.Stop(shutdownCtx)
		insightsModule.Stop(shutdownCtx)
		scheduler.Stop(shutdownCtx)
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
