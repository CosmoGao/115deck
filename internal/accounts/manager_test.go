package accounts

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/openapi"
	"github.com/CosmoGao/115deck/internal/risk"
)

type stubProvider struct {
	ch      provider.ChannelType
	down    atomic.Bool
	expired atomic.Bool
}

func (s *stubProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Channel: s.ch, UserInfo: true, FileInfo: true, ListDir: true, Mkdir: true, UploadInit: true}
}
func (s *stubProvider) GetFileInfo(_ context.Context, id string) (*provider.FileInfo, error) {
	if s.expired.Load() {
		return nil, &provider.APIError{Channel: s.ch, Sentinel: provider.ErrAuthExpired}
	}
	return &provider.FileInfo{FileID: id, ParentCID: "42", Name: "demo.mkv"}, nil
}
func (s *stubProvider) UserInfo(_ context.Context) (*provider.UserInfo, error) {
	if s.down.Load() {
		return nil, provider.ErrOpenAPIUnavailable
	}
	return &provider.UserInfo{UserID: "1001", UserName: "u", SpaceTotal: 100, SpaceUsed: 10, ChannelUsed: s.ch}, nil
}
func (s *stubProvider) ListDir(_ context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
	return &provider.DirListing{CID: cid, Entries: []provider.DirEntry{}, Offset: offset, Limit: limit, ChannelUsed: s.ch}, nil
}
func (s *stubProvider) Mkdir(_ context.Context, _, name string) (*provider.MkdirResult, error) {
	return &provider.MkdirResult{CID: "1", Name: name, ChannelUsed: s.ch}, nil
}
func (s *stubProvider) UploadInit(_ context.Context, _ provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	return &provider.UploadInitResult{Status: provider.StatusRapidHit, FileID: "1", ChannelUsed: s.ch}, nil
}
func (s *stubProvider) UploadResumeToken(_ context.Context, _ provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	return &provider.ResumeTokenResult{ChannelUsed: s.ch}, nil
}

func TestAccountManagerLifecycleRoutingDegradationAndDeleteCleanup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(dir, "deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	key, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(dir, ".master.key"))
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatalf("vault: %v", err)
	}

	bus := events.NewMemoryBus()
	authStore := auth.NewStore(database, vault, dir)
	tm := auth.NewTokenManager(auth.TokenManagerConfig{Store: authStore, EventBus: bus})
	cm := auth.NewCookieManager(auth.CookieManagerConfig{Store: authStore, EventBus: bus})
	guard := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 100, FileInterval: 0, FileJitter: 0, EventBus: bus})

	oaStub := &stubProvider{ch: provider.ChannelOpenAPI}
	ckStub := &stubProvider{ch: provider.ChannelCookie}

	mgr := NewManager(ManagerConfig{
		DB:                   database,
		Vault:                vault,
		AuthStore:            authStore,
		TokenManager:         tm,
		CookieManager:        cm,
		RiskGuard:            guard,
		EventBus:             bus,
		UnavailableThreshold: 1,
		OpenAPIProviderFactory: func(accountID string) provider.CloudProvider {
			return oaStub
		},
		CookieProviderFactory: func(accountID string) provider.CloudProvider {
			return ckStub
		},
	})

	acc, err := mgr.CreateAccount(ctx, CreateAccountInput{
		Name:                "Family NAS",
		RoutingMode:         provider.RoutingOpenAPIPreferred,
		AllowCookieFallback: true,
	})
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if acc.Status != provider.StatusUnconfigured || acc.AppID != "" {
		t.Fatalf("unexpected initial account: %+v", acc)
	}

	// 写入 OpenAPI 令牌（自动双写 auth_state.<id>.enc）与 Cookie 凭据。
	if _, err := tm.SaveInitialTokens(ctx, acc.ID, "100334455", &openapi.TokenResult{
		AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 7200,
	}); err != nil {
		t.Fatalf("SaveInitialTokens: %v", err)
	}
	if _, _, err := mgr.ImportCookie(ctx, acc.ID, "UID=1001_A1_1; CID=cid_mock_1; SEID=seid_mock_1", auth.ChannelAlipayMini); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}

	backupPath, _ := authStore.BackupPath(acc.ID)
	if _, err := os.Stat(backupPath); err != nil {
		t.Fatalf("expected backup file at %s: %v", backupPath, err)
	}

	// 模拟 OpenAPI 不可用 -> 自动降级至 Cookie -> OpenAPI 恢复后手动探活切回 OpenAPI。
	oaStub.down.Store(true)
	info, view, err := mgr.ProbeAccount(ctx, acc.ID)
	if err != nil {
		t.Fatalf("ProbeAccount degraded: %v", err)
	}
	if info.ChannelUsed != provider.ChannelCookie || view.Status != provider.StatusDegradedCookie || !view.Degraded {
		t.Fatalf("expected degraded_cookie via cookie channel, got info=%+v view=%+v", info, view)
	}

	oaStub.down.Store(false)
	info2, view2, err := mgr.ProbeAccount(ctx, acc.ID)
	if err != nil {
		t.Fatalf("ProbeAccount recovered: %v", err)
	}
	if info2.ChannelUsed != provider.ChannelOpenAPI || view2.Status != provider.StatusActiveOpenAPI || view2.Degraded {
		t.Fatalf("expected recovery to active_openapi, got info=%+v view=%+v", info2, view2)
	}

	// 校验能力摘要。
	caps, err := mgr.ListCapabilitySummaries(ctx)
	if err != nil || len(caps) != 1 || caps[0].ActiveChannel != provider.ChannelOpenAPI {
		t.Fatalf("unexpected capability summaries: %+v err=%v", caps, err)
	}

	file, err := mgr.InspectRemoteFile(ctx, acc.ID, "7")
	if err != nil || file.FileID != "7" || file.ChannelUsed != provider.ChannelOpenAPI {
		t.Fatalf("inspect: %+v %v", file, err)
	}
	// 真实的账号策略变更会替换路由。即使执行器持有旧引用，也不能继续使用已停用的通道。
	original, err := mgr.GetRouter(ctx, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := original.PinnedChannel(provider.ChannelOpenAPI)
	if err != nil {
		t.Fatal(err)
	}
	mode := provider.RoutingCookieOnly
	if _, err := mgr.UpdateAccount(ctx, acc.ID, UpdateAccountInput{RoutingMode: &mode}); err != nil {
		t.Fatal(err)
	}
	if _, err := pinned.Mkdir(ctx, "12", "demo"); !errors.Is(err, provider.ErrChannelNotConfigured) {
		t.Fatalf("stale pin: %v", err)
	}
	if _, err := original.PinnedChannel(provider.ChannelOpenAPI); !errors.Is(err, provider.ErrChannelNotConfigured) {
		t.Fatalf("stale router: %v", err)
	}
	mode = provider.RoutingOpenAPIPreferred
	if _, err := mgr.UpdateAccount(ctx, acc.ID, UpdateAccountInput{RoutingMode: &mode}); err != nil {
		t.Fatal(err)
	}

	oaStub.expired.Store(true)
	ckStub.expired.Store(true)
	if _, err := mgr.InspectRemoteFile(ctx, acc.ID, "7"); !provider.IsAuthExpired(err) {
		t.Fatalf("inspect expired: %v", err)
	}
	var status string
	if err := database.QueryRowContext(ctx, "SELECT refresh_status FROM auth_credentials WHERE account_id=? AND auth_type='cookie'", acc.ID).Scan(&status); err != nil || status != auth.RefreshStatusExpired {
		t.Fatalf("cookie status=%s err=%v", status, err)
	}

	current, err := mgr.GetRouter(ctx, acc.ID)
	if err != nil {
		t.Fatal(err)
	}
	currentPin, err := current.PinnedChannel(provider.ChannelOpenAPI)
	if err != nil {
		t.Fatal(err)
	}
	// 删除账号应连带清理 .enc 备份文件。
	if err := mgr.DeleteAccount(ctx, acc.ID); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}
	if _, err := currentPin.Mkdir(ctx, "12", "demo"); !errors.Is(err, provider.ErrChannelNotConfigured) {
		t.Fatalf("deleted account pin: %v", err)
	}
	if _, err := os.Stat(backupPath); !os.IsNotExist(err) {
		t.Fatalf("expected backup file %s removed on DeleteAccount, err=%v", backupPath, err)
	}
	_ = time.Now()
}

func TestUpdateAccountPreservesRiskPausedAndAuthExpired(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(dir, "deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	key, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(dir, ".master.key"))
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatalf("vault: %v", err)
	}

	bus := events.NewMemoryBus()
	authStore := auth.NewStore(database, vault, dir)
	tm := auth.NewTokenManager(auth.TokenManagerConfig{Store: authStore, EventBus: bus})
	cm := auth.NewCookieManager(auth.CookieManagerConfig{Store: authStore, EventBus: bus})
	var mgr *Manager
	guard := risk.NewGuard(risk.Config{
		RequestsPerSecond: 1000,
		Burst:             100,
		EventBus:          bus,
		OnStateChange: func(st risk.AccountState) {
			if mgr != nil {
				mgr.HandleRiskStateChange(st)
			}
		},
	})
	mgr = NewManager(ManagerConfig{
		DB:            database,
		Vault:         vault,
		AuthStore:     authStore,
		TokenManager:  tm,
		CookieManager: cm,
		RiskGuard:     guard,
		EventBus:      bus,
		OpenAPIProviderFactory: func(accountID string) provider.CloudProvider {
			return &stubProvider{ch: provider.ChannelOpenAPI}
		},
		CookieProviderFactory: func(accountID string) provider.CloudProvider {
			return &stubProvider{ch: provider.ChannelCookie}
		},
	})

	acc, err := mgr.CreateAccount(ctx, CreateAccountInput{
		Name:                "ProtectStatus",
		RoutingMode:         provider.RoutingOpenAPIOnly,
		AllowCookieFallback: false,
	})
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if _, err := tm.SaveInitialTokens(ctx, acc.ID, "100334455", &openapi.TokenResult{
		AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 7200,
	}); err != nil {
		t.Fatalf("SaveInitialTokens: %v", err)
	}
	_, _ = mgr.RefreshRouter(ctx, acc.ID)

	// 1. 处于活跃风控熔断（risk_paused）时重命名或修改策略，数据库与视图状态均不得被覆盖回 active。
	guard.TriggerCircuit(acc.ID, risk.TriggerRateLimit, "http 429")
	newName := "RenamedDuringRisk"
	allowFB := true
	updated, err := mgr.UpdateAccount(ctx, acc.ID, UpdateAccountInput{Name: &newName, AllowCookieFallback: &allowFB})
	if err != nil {
		t.Fatalf("UpdateAccount during risk_paused: %v", err)
	}
	if updated.Status != provider.StatusRiskPaused || !updated.Risk.Paused {
		t.Fatalf("expected risk_paused preserved after UpdateAccount, got %+v", updated)
	}
	var dbStatus string
	_ = database.QueryRowContext(ctx, `SELECT status FROM accounts WHERE id = ?`, acc.ID).Scan(&dbStatus)
	if dbStatus != string(provider.StatusRiskPaused) {
		t.Fatalf("expected DB accounts.status=risk_paused, got %q", dbStatus)
	}

	// 2. 解除风控后标记 OpenAPI 认证过期（auth_expired）：修改名称/AppID 不得覆盖 auth_expired，且失效通道被摘除。
	if _, err := mgr.ResumeRisk(ctx, acc.ID); err != nil {
		t.Fatalf("ResumeRisk: %v", err)
	}
	if err := mgr.MarkAuthExpired(ctx, acc.ID, auth.AuthTypeOpenAPI, "token revoked"); err != nil {
		t.Fatalf("MarkAuthExpired: %v", err)
	}

	renamedAgain := "RenamedDuringExpired"
	newAppID := "100778899"
	updated2, err := mgr.UpdateAccount(ctx, acc.ID, UpdateAccountInput{Name: &renamedAgain, AppID: &newAppID})
	if err != nil {
		t.Fatalf("UpdateAccount during auth_expired: %v", err)
	}
	if updated2.Status != provider.StatusAuthExpired {
		t.Fatalf("expected auth_expired preserved after UpdateAccount, got %+v", updated2)
	}
	_ = database.QueryRowContext(ctx, `SELECT status FROM accounts WHERE id = ?`, acc.ID).Scan(&dbStatus)
	if dbStatus != string(provider.StatusAuthExpired) {
		t.Fatalf("expected DB accounts.status=auth_expired, got %q", dbStatus)
	}

	// 确认 MarkAuthExpired 后活体路由器已同步摘除已过期的 OpenAPI 通道（调用 UserInfo 返回 ErrChannelNotConfigured）。
	rt, err := mgr.GetRouter(ctx, acc.ID)
	if err != nil {
		t.Fatalf("GetRouter: %v", err)
	}
	if _, err := rt.UserInfo(ctx); err == nil {
		t.Fatal("expected expired openapi provider to be detached from live router")
	}
}
