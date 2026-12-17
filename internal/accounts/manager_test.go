package accounts

import (
	"context"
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
	ch   provider.ChannelType
	down atomic.Bool
}

func (s *stubProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Channel: s.ch, UserInfo: true, ListDir: true, Mkdir: true, UploadInit: true}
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

	// 删除账号应连带清理 .enc 备份文件。
	if err := mgr.DeleteAccount(ctx, acc.ID); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}
	if _, err := os.Stat(backupPath); !os.IsNotExist(err) {
		t.Fatalf("expected backup file %s removed on DeleteAccount, err=%v", backupPath, err)
	}
	_ = time.Now()
}
