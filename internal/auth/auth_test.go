package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/lock"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/cookie"
	"github.com/CosmoGao/115deck/internal/provider/openapi"
)

func setupTestEnv(t *testing.T) (*db.DB, *crypto.Vault, string, *Store) {
	t.Helper()
	dir := t.TempDir()
	database, err := db.Open(context.Background(), filepath.Join(dir, "115deck.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate db: %v", err)
	}

	key, err := crypto.LoadOrGenerateMasterKey("", filepath.Join(dir, ".master.key"))
	if err != nil {
		t.Fatalf("load master key: %v", err)
	}
	vault, err := crypto.NewVault(key)
	if err != nil {
		t.Fatalf("new vault: %v", err)
	}
	store := NewStore(database, vault, dir)
	return database, vault, dir, store
}

func insertTestAccount(t *testing.T, database *db.DB, id, name, status string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := database.ExecContext(context.Background(), `
		INSERT INTO accounts (id, name, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)`,
		id, name, status, now, now,
	)
	if err != nil {
		t.Fatalf("insert test account: %v", err)
	}
}

type mockRefresher struct {
	mu           sync.Mutex
	calls        atomic.Int32
	receivedRTs  []string
	delay        time.Duration
	nextAT       string
	nextRT       string
	nextTTL      int64
	err          error
}

func (m *mockRefresher) RefreshToken(_ context.Context, refreshToken string) (*openapi.TokenResult, error) {
	m.calls.Add(1)
	m.mu.Lock()
	m.receivedRTs = append(m.receivedRTs, refreshToken)
	delay := m.delay
	err := m.err
	at := m.nextAT
	rt := m.nextRT
	ttl := m.nextTTL
	m.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}
	if err != nil {
		return nil, err
	}
	return &openapi.TokenResult{
		AccessToken:  at,
		RefreshToken: rt,
		ExpiresIn:    ttl,
	}, nil
}

func TestTokenManager_50GoroutinesConcurrentRefreshExactlyOnce(t *testing.T) {
	database, _, dir, store := setupTestEnv(t)
	insertTestAccount(t, database, "acc-race", "Primary", string(provider.StatusActiveOpenAPI))

	fl, err := lock.Acquire(filepath.Join(dir, "115deck.lock"))
	if err != nil {
		t.Fatalf("acquire flock: %v", err)
	}
	defer func() { _ = fl.Release() }()

	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	ref := &mockRefresher{
		delay:   20 * time.Millisecond,
		nextAT:  "access-v2-fresh",
		nextRT:  "refresh-v2-fresh",
		nextTTL: 7200,
	}
	tm := NewTokenManager(TokenManagerConfig{
		Store:              store,
		Refresher:          ref,
		FileLock:           fl,
		Clock:              clock,
		MinRefreshCooldown: 60 * time.Second,
	})

	// 写入初始 v1 令牌并推进时间使其过期。
	initSnap, err := tm.SaveInitialTokens(context.Background(), "acc-race", "900001", &openapi.TokenResult{
		AccessToken:  "access-v1-expired",
		RefreshToken: "refresh-v1-onetime",
		ExpiresIn:    3600,
	})
	if err != nil {
		t.Fatalf("SaveInitialTokens failed: %v", err)
	}
	if initSnap.TokenVersion != 1 {
		t.Fatalf("expected initial token_version=1, got %d", initSnap.TokenVersion)
	}
	advance(2 * time.Hour)

	// 50 个 goroutine 在同一起跑线并发触发同一账号的过期 access_token 刷新。
	const workers = 50
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]TokenSnapshot, workers)
	errs := make([]error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			if idx%2 == 0 {
				results[idx], errs[idx] = tm.GetToken(context.Background(), "acc-race")
			} else {
				results[idx], errs[idx] = tm.Refresh(context.Background(), "acc-race", 1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if got := ref.calls.Load(); got != 1 {
		t.Fatalf("expected mock upstream to receive STRICTLY 1 refreshToken call, got %d", got)
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if results[i].AccessToken != "access-v2-fresh" || results[i].TokenVersion != 2 {
			t.Fatalf("worker %d got unexpected snapshot: %+v", i, results[i])
		}
	}

	// 验证 SQLite 与 .enc 应急备份均已递增至 version=2、密文不含明文且权限为 0600。
	dbRec, err := store.GetOpenAPICredential(context.Background(), "acc-race")
	if err != nil {
		t.Fatalf("read sqlite credential: %v", err)
	}
	if dbRec.TokenVersion != 2 || dbRec.Payload.RefreshToken != "refresh-v2-fresh" || dbRec.RefreshStatus != RefreshStatusIdle {
		t.Fatalf("unexpected sqlite credential after refresh: %+v", dbRec)
	}

	backupPath, err := store.BackupPath("acc-race")
	if err != nil {
		t.Fatalf("BackupPath: %v", err)
	}
	fi, err := os.Stat(backupPath)
	if err != nil {
		t.Fatalf("stat backup file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected backup perm 0600, got %o", fi.Mode().Perm())
	}
	rawBackup, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("read raw backup: %v", err)
	}
	if strings.Contains(string(rawBackup), "refresh-v2-fresh") || strings.Contains(string(rawBackup), "access-v2-fresh") {
		t.Fatalf("backup file must be AES-256-GCM ciphertext, found plaintext token")
	}
	if _, err := os.Stat(backupPath + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no lingering .tmp file after atomic rename")
	}

	// 验证释放进程级 flock 后拒绝执行滚动刷新。
	if err := fl.Release(); err != nil {
		t.Fatalf("release flock: %v", err)
	}
	if _, err := tm.Refresh(context.Background(), "acc-race", 2); !errors.Is(err, ErrProcessLockNotHeld) {
		t.Fatalf("expected ErrProcessLockNotHeld when flock released, got %v", err)
	}
}

func TestTokenManager_StartupSelfHealingFromHigherVersionBackup(t *testing.T) {
	database, vault, dir, store := setupTestEnv(t)
	insertTestAccount(t, database, "acc-heal", "Healed", string(provider.StatusActiveOpenAPI))

	bus := events.NewMemoryBus()
	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	evCh, unsub := bus.Subscribe(subCtx, 8)
	defer unsub()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ref := &mockRefresher{
		nextAT:  "at-v4",
		nextRT:  "rt-v4",
		nextTTL: 7200,
	}
	tm1 := NewTokenManager(TokenManagerConfig{
		Store:     store,
		Refresher: ref,
		EventBus:  bus,
		Clock:     func() time.Time { return now },
	})

	// 1. 先在 SQLite 写入 v1 凭据。
	if _, err := tm1.SaveInitialTokens(context.Background(), "acc-heal", "900002", &openapi.TokenResult{
		AccessToken:  "at-v1-stale",
		RefreshToken: "rt-v1-stale",
		ExpiresIn:    7200,
	}); err != nil {
		t.Fatalf("SaveInitialTokens: %v", err)
	}

	// 2. 模拟 SQLite 滞后（停留在 v1），但应急 .enc 备份文件已推进至 v3。
	v3Payload := OpenAPITokenPayload{
		AccessToken:  "at-v3-backup",
		RefreshToken: "rt-v3-backup",
		ExpiresAt:    now.Add(2 * time.Hour),
		TTLSeconds:   7200,
		UpdatedAt:    now.Add(10 * time.Minute),
	}
	encV3, err := vault.EncryptJSON(v3Payload)
	if err != nil {
		t.Fatalf("EncryptJSON v3: %v", err)
	}
	if err := store.WriteOpenAPIBackup(openAPICredentialRecord{
		AccountID:        "acc-heal",
		EncryptedPayload: encV3,
		Payload:          v3Payload,
		TokenVersion:     3,
		AccessExpiresAt:  v3Payload.ExpiresAt,
		RefreshStatus:    RefreshStatusIdle,
		LastRefreshedAt:  v3Payload.UpdatedAt,
		UpdatedAt:        v3Payload.UpdatedAt,
	}); err != nil {
		t.Fatalf("WriteOpenAPIBackup v3: %v", err)
	}

	// 3. 模拟重启构造全新的 Store 与 TokenManager 并执行启动自愈。
	storeRestart := NewStore(database, vault, dir)
	tmRestart := NewTokenManager(TokenManagerConfig{
		Store:     storeRestart,
		Refresher: ref,
		EventBus:  bus,
		Clock:     func() time.Time { return now.Add(15 * time.Minute) },
	})

	healedCount, err := tmRestart.ReconcileOnStartup(context.Background())
	if err != nil {
		t.Fatalf("ReconcileOnStartup failed: %v", err)
	}
	if healedCount != 1 {
		t.Fatalf("expected healedCount=1, got %d", healedCount)
	}

	// 确认 SQLite 已自动恢复至 v3 最新 refresh_token。
	rec, err := storeRestart.GetOpenAPICredential(context.Background(), "acc-heal")
	if err != nil {
		t.Fatalf("GetOpenAPICredential: %v", err)
	}
	if rec.TokenVersion != 3 || rec.Payload.RefreshToken != "rt-v3-backup" || rec.Payload.AccessToken != "at-v3-backup" {
		t.Fatalf("sqlite was not healed from backup: %+v", rec)
	}

	// 确认后续刷新使用的是恢复后的 v3 refresh_token（绝不提交旧 v1）。
	if _, err := tmRestart.Refresh(context.Background(), "acc-heal", 3); err != nil {
		t.Fatalf("Refresh after heal failed: %v", err)
	}
	if len(ref.receivedRTs) != 1 || ref.receivedRTs[0] != "rt-v3-backup" {
		t.Fatalf("expected refresh to submit rt-v3-backup, got %v", ref.receivedRTs)
	}

	// 验证自愈事件已发出。
	foundReconcile := false
	for {
		select {
		case ev := <-evCh:
			if ev.Type == EventTokenReconciled {
				foundReconcile = true
			}
		default:
			goto done
		}
	}
done:
	if !foundReconcile {
		t.Fatalf("expected EventTokenReconciled event on bus")
	}
}

func TestTokenManager_KeepaliveAndExpiryAlert(t *testing.T) {
	database, _, _, store := setupTestEnv(t)
	insertTestAccount(t, database, "acc-ka", "Keepalive", string(provider.StatusActiveOpenAPI))

	bus := events.NewMemoryBus()
	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	evCh, unsub := bus.Subscribe(subCtx, 16)
	defer unsub()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ref := &mockRefresher{
		nextAT:  "at-v2",
		nextRT:  "rt-v2",
		nextTTL: 1000,
	}
	tm := NewTokenManager(TokenManagerConfig{
		Store:              store,
		Refresher:          ref,
		EventBus:           bus,
		KeepaliveRatio:     0.20,
		MinRefreshCooldown: 60 * time.Second,
		MaxRefreshFailures: 2,
		Clock:              func() time.Time { return now },
	})

	if _, err := tm.SaveInitialTokens(context.Background(), "acc-ka", "900003", &openapi.TokenResult{
		AccessToken:  "at-v1",
		RefreshToken: "rt-v1",
		ExpiresIn:    1000,
	}); err != nil {
		t.Fatalf("SaveInitialTokens: %v", err)
	}

	// 剩余寿命 50% (> 20%)，保活不应触发刷新。
	now = now.Add(500 * time.Second)
	if err := tm.RunKeepaliveOnce(context.Background()); err != nil {
		t.Fatalf("RunKeepaliveOnce at 50%%: %v", err)
	}
	if ref.calls.Load() != 0 {
		t.Fatalf("expected 0 refresh at 50%% remaining lifetime, got %d", ref.calls.Load())
	}

	// 剩余寿命 15% (< 20%) 且已过冷却期，应主动静默续期。
	now = now.Add(350 * time.Second)
	if err := tm.RunKeepaliveOnce(context.Background()); err != nil {
		t.Fatalf("RunKeepaliveOnce at 15%%: %v", err)
	}
	if ref.calls.Load() != 1 {
		t.Fatalf("expected 1 proactive keepalive refresh, got %d", ref.calls.Load())
	}

	// 模拟连续刷新失败超阈值（2 次）后转 auth_expired 并推送告警事件。
	ref.mu.Lock()
	ref.err = errors.New("upstream temporary failure")
	ref.mu.Unlock()

	now = now.Add(850 * time.Second)
	_ = tm.RunKeepaliveOnce(context.Background())
	now = now.Add(120 * time.Second)
	_ = tm.RunKeepaliveOnce(context.Background())

	var accStatus string
	if err := database.QueryRowContext(context.Background(), `SELECT status FROM accounts WHERE id = ?`, "acc-ka").Scan(&accStatus); err != nil {
		t.Fatalf("query account status: %v", err)
	}
	if accStatus != string(provider.StatusAuthExpired) {
		t.Fatalf("expected account status auth_expired, got %q", accStatus)
	}

	foundExpired := false
	for {
		select {
		case ev := <-evCh:
			if ev.Type == EventAuthExpired {
				foundExpired = true
			}
		default:
			goto doneAlert
		}
	}
doneAlert:
	if !foundExpired {
		t.Fatalf("expected EventAuthExpired alert on bus")
	}
}

type mockPKCEClient struct {
	mu                sync.Mutex
	gotClientID       string
	gotChallenge      string
	gotMethod         string
	gotVerifier       string
	pollStatus        int
	pollMsg           string
	tokenRes          *openapi.TokenResult
}

func (m *mockPKCEClient) AuthDeviceCode(_ context.Context, clientID, codeChallenge, method string) (*openapi.DeviceCodeResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gotClientID = clientID
	m.gotChallenge = codeChallenge
	m.gotMethod = method
	return &openapi.DeviceCodeResult{
		UID:    "pkce-uid-1",
		Time:   1700000000,
		QRCode: "https://115.com/scan/pkce-uid-1",
		Sign:   "pkce-sign-1",
	}, nil
}

func (m *mockPKCEClient) QRCodeStatus(_ context.Context, _ string, _ int64, _ string) (*openapi.QRCodeStatusResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &openapi.QRCodeStatusResult{Status: m.pollStatus, Message: m.pollMsg}, nil
}

func (m *mockPKCEClient) DeviceCodeToToken(_ context.Context, _ string, codeVerifier string) (*openapi.TokenResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gotVerifier = codeVerifier
	return m.tokenRes, nil
}

func TestPKCEManager_FlowChallengeAndVerifierErasure(t *testing.T) {
	database, _, _, store := setupTestEnv(t)
	insertTestAccount(t, database, "acc-pkce", "PKCE", string(provider.StatusUnconfigured))

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tm := NewTokenManager(TokenManagerConfig{
		Store: store,
		Clock: func() time.Time { return now },
	})
	client := &mockPKCEClient{
		pollStatus: 0,
		tokenRes: &openapi.TokenResult{
			AccessToken:  "pkce-at",
			RefreshToken: "pkce-rt",
			ExpiresIn:    7200,
		},
	}
	pm := NewPKCEManager(client, tm, 5*time.Minute, func() time.Time { return now })

	// 必须提供用户配置的 AppID，严禁默认回退公共 AppID。
	if _, err := pm.Start(context.Background(), "acc-pkce", "   "); !errors.Is(err, ErrInvalidAppID) {
		t.Fatalf("expected ErrInvalidAppID for empty app_id, got %v", err)
	}

	started, err := pm.Start(context.Background(), "acc-pkce", "10019999")
	if err != nil {
		t.Fatalf("PKCE Start failed: %v", err)
	}
	if pm.ActiveSessionCount() != 1 {
		t.Fatalf("expected 1 active pkce session, got %d", pm.ActiveSessionCount())
	}

	// 获取内存 verifier 切片底层数组引用以验证换票后被覆写擦除。
	pm.mu.Lock()
	verifierBacking := pm.sessions[started.SessionID].verifier
	pm.mu.Unlock()
	if len(verifierBacking) < 43 || len(verifierBacking) > 128 {
		t.Fatalf("code_verifier length %d out of RFC 7636 [43,128] range", len(verifierBacking))
	}

	// waiting -> scanned -> authorized
	p0, err := pm.Poll(context.Background(), started.SessionID)
	if err != nil || p0.Status != QRStatusWaiting {
		t.Fatalf("expected waiting, got %+v err=%v", p0, err)
	}
	client.pollStatus = 1
	p1, err := pm.Poll(context.Background(), started.SessionID)
	if err != nil || p1.Status != QRStatusScanned {
		t.Fatalf("expected scanned, got %+v err=%v", p1, err)
	}
	client.pollStatus = 2
	p2, err := pm.Poll(context.Background(), started.SessionID)
	if err != nil || p2.Status != QRStatusAuthorized || p2.TokenVersion != 1 {
		t.Fatalf("expected authorized v1, got %+v err=%v", p2, err)
	}

	// 验证 code_challenge == base64url(SHA256(code_verifier))。
	if ComputeCodeChallenge(client.gotVerifier) != client.gotChallenge {
		t.Fatalf("code_challenge mismatch with exchanged code_verifier")
	}
	if strings.ContainsAny(client.gotChallenge, "+/=") {
		t.Fatalf("code_challenge must be RFC 7636 base64url without padding: %q", client.gotChallenge)
	}

	// 验证换票完成后立即从内存删除会话且 verifier 字节已清零。
	if pm.ActiveSessionCount() != 0 {
		t.Fatalf("expected 0 active pkce sessions after exchange")
	}
	for i, b := range verifierBacking {
		if b != 0 {
			t.Fatalf("expected verifier byte %d to be zeroed after exchange, got %d", i, b)
		}
	}

	// 验证 TTL 超时自动擦除会话。
	started2, err := pm.Start(context.Background(), "acc-pkce", "10019999")
	if err != nil {
		t.Fatalf("second Start failed: %v", err)
	}
	pm.mu.Lock()
	v2Backing := pm.sessions[started2.SessionID].verifier
	pm.mu.Unlock()
	now = now.Add(6 * time.Minute)
	pExp, err := pm.Poll(context.Background(), started2.SessionID)
	if err != nil || pExp.Status != QRStatusExpired {
		t.Fatalf("expected expired status after TTL, got %+v err=%v", pExp, err)
	}
	for _, b := range v2Backing {
		if b != 0 {
			t.Fatalf("expected expired verifier to be zeroed")
		}
	}
}

type mockCookieAuthClient struct {
	pollStatus int
	cookieSet  *cookie.CookieSet
}

func (m *mockCookieAuthClient) StartQRCode(_ context.Context, ch string) (*cookie.QRCodeStartResult, error) {
	return &cookie.QRCodeStartResult{
		UID:    "ck-qr-" + ch,
		Time:   1700000000,
		Sign:   "ck-sign",
		QRCode: "https://115.com/qr/" + ch,
	}, nil
}

func (m *mockCookieAuthClient) PollQRCode(_ context.Context, _ string, _ int64, _ string) (*cookie.QRCodePollResult, error) {
	return &cookie.QRCodePollResult{Status: m.pollStatus}, nil
}

func (m *mockCookieAuthClient) ExchangeQRCode(_ context.Context, ch, _ string) (*cookie.CookieSet, error) {
	cs := *m.cookieSet
	cs.ClientChannel = ch
	return &cs, nil
}

type stubProbeProvider struct {
	info *provider.UserInfo
	err  error
}

func (s *stubProbeProvider) UserInfo(_ context.Context) (*provider.UserInfo, error) {
	return s.info, s.err
}
func (s *stubProbeProvider) ListDir(_ context.Context, _ string, _, _ int64) (*provider.DirListing, error) {
	return nil, nil
}
func (s *stubProbeProvider) Mkdir(_ context.Context, _, _ string) (*provider.MkdirResult, error) {
	return nil, nil
}
func (s *stubProbeProvider) UploadInit(_ context.Context, _ provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	return nil, nil
}
func (s *stubProbeProvider) UploadResumeToken(_ context.Context, _ provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	return nil, nil
}
func (s *stubProbeProvider) Capabilities() provider.Capabilities {
	return provider.Capabilities{Channel: provider.ChannelCookie}
}

func TestCookieManager_QRFlowImportValidationAndProbeExpiry(t *testing.T) {
	database, _, _, store := setupTestEnv(t)
	insertTestAccount(t, database, "acc-ck", "CookieAcc", string(provider.StatusUnconfigured))

	bus := events.NewMemoryBus()
	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	evCh, unsub := bus.Subscribe(subCtx, 16)
	defer unsub()

	mockClient := &mockCookieAuthClient{
		pollStatus: 0,
		cookieSet: &cookie.CookieSet{
			UID:  "3003_A1_100",
			CID:  "cid-val",
			SEID: "seid-val",
		},
	}

	cm := NewCookieManager(CookieManagerConfig{
		Store:      store,
		AuthClient: mockClient,
		EventBus:   bus,
		ValidateCookie: func(_ context.Context, cs cookie.CookieSet) (*provider.UserInfo, error) {
			if cs.SEID == "dead-seid" {
				return nil, provider.ErrAuthExpired
			}
			return &provider.UserInfo{UserID: "3003", SpaceTotal: 9999, SpaceUsed: 1111}, nil
		},
	})

	// 默认渠道为 alipaymini，拒绝非独立端渠道 web。
	if _, err := cm.StartQR(context.Background(), "acc-ck", "web"); !errors.Is(err, ErrUnsupportedChannel) {
		t.Fatalf("expected ErrUnsupportedChannel for web, got %v", err)
	}
	started, err := cm.StartQR(context.Background(), "acc-ck", "")
	if err != nil || started.ClientChannel != ChannelAlipayMini {
		t.Fatalf("expected default alipaymini channel, got %+v err=%v", started, err)
	}

	// waiting -> scanned -> authorized
	if res, err := cm.PollQR(context.Background(), started.SessionID); err != nil || res.Status != QRStatusWaiting {
		t.Fatalf("expected waiting, got %+v err=%v", res, err)
	}
	mockClient.pollStatus = 1
	if res, err := cm.PollQR(context.Background(), started.SessionID); err != nil || res.Status != QRStatusScanned {
		t.Fatalf("expected scanned, got %+v err=%v", res, err)
	}
	mockClient.pollStatus = 2
	if res, err := cm.PollQR(context.Background(), started.SessionID); err != nil || res.Status != QRStatusAuthorized || res.UserID != "3003" {
		t.Fatalf("expected authorized uid 3003, got %+v err=%v", res, err)
	}

	// 验证 CookieSource 可解密读取落盘凭据。
	cs, err := cm.AccountCookieSource("acc-ck").GetCookie(context.Background())
	if err != nil || cs.UID != "3003_A1_100" || cs.ClientChannel != ChannelAlipayMini {
		t.Fatalf("unexpected cookie from store: %+v err=%v", cs, err)
	}

	// 验证应急 Cookie 导入格式与探活校验。
	if _, err := cm.ImportCookie(context.Background(), "acc-ck", "UID=missing-others", "tv"); !errors.Is(err, ErrInvalidCookieFormat) {
		t.Fatalf("expected ErrInvalidCookieFormat, got %v", err)
	}
	if _, err := cm.ImportCookie(context.Background(), "acc-ck", "UID=3003_T1_1; CID=c1; SEID=dead-seid", "tv"); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired for dead imported cookie, got %v", err)
	}
	if info, err := cm.ImportCookie(context.Background(), "acc-ck", "Cookie: UID=3003_T1_2; CID=c2; SEID=live-seid; KID=k2", "tv"); err != nil || info.SpaceTotal != 9999 {
		t.Fatalf("valid ImportCookie failed: %+v err=%v", info, err)
	}

	// 验证探活失败时转 auth_expired 并发送告警事件。
	_, err = cm.ProbeAccount(context.Background(), "acc-ck", &stubProbeProvider{err: provider.ErrAuthExpired})
	if !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired from probe, got %v", err)
	}
	var status string
	if err := database.QueryRowContext(context.Background(), `SELECT status FROM accounts WHERE id = ?`, "acc-ck").Scan(&status); err != nil {
		t.Fatalf("query account status: %v", err)
	}
	if status != string(provider.StatusAuthExpired) {
		t.Fatalf("expected account status auth_expired, got %q", status)
	}
	select {
	case ev := <-evCh:
		if ev.Type != EventCookieExpired {
			t.Fatalf("expected EventCookieExpired, got %q", ev.Type)
		}
	default:
		t.Fatalf("expected EventCookieExpired alert on bus")
	}
}

func TestTokenManager_ConcurrentAuthExpiredCallsUpstreamOnceAndAlertsOnce(t *testing.T) {
	database, _, _, store := setupTestEnv(t)
	insertTestAccount(t, database, "acc-exp-race", "ExpiredRace", string(provider.StatusActiveOpenAPI))

	bus := events.NewMemoryBus()
	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	evCh, unsub := bus.Subscribe(subCtx, 64)
	defer unsub()

	ref := &mockRefresher{
		delay: 20 * time.Millisecond,
		err:   provider.ErrAuthExpired,
	}
	tm := NewTokenManager(TokenManagerConfig{
		Store:     store,
		Refresher: ref,
		EventBus:  bus,
	})
	if _, err := tm.SaveInitialTokens(context.Background(), "acc-exp-race", "900010", &openapi.TokenResult{
		AccessToken:  "at-v1",
		RefreshToken: "rt-v1-revoked",
		ExpiresIn:    3600,
	}); err != nil {
		t.Fatalf("SaveInitialTokens: %v", err)
	}

	const workers = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, errs[idx] = tm.Refresh(context.Background(), "acc-exp-race", 1)
		}(i)
	}
	close(start)
	wg.Wait()

	if got := ref.calls.Load(); got != 1 {
		t.Fatalf("expected strictly 1 upstream call on concurrent ErrAuthExpired, got %d", got)
	}
	for i, err := range errs {
		if !errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("worker %d expected ErrAuthExpired, got %v", i, err)
		}
	}

	var expiredEvents int
	for {
		select {
		case ev := <-evCh:
			if ev.Type == EventAuthExpired {
				expiredEvents++
			}
		default:
			goto doneCount
		}
	}
doneCount:
	if expiredEvents != 1 {
		t.Fatalf("expected strictly 1 EventAuthExpired alert, got %d", expiredEvents)
	}
	var auditCount int
	if err := database.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit_events WHERE account_id = ? AND event_type = ?`, "acc-exp-race", EventAuthExpired).Scan(&auditCount); err != nil {
		t.Fatalf("query audit_events count: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("expected strictly 1 audit_events row, got %d", auditCount)
	}
}

type blockingRefresher struct {
	started    chan struct{}
	release    chan struct{}
	calls      atomic.Int32
	ctxErrSeen atomic.Value
}

func (b *blockingRefresher) RefreshToken(ctx context.Context, _ string) (*openapi.TokenResult, error) {
	b.calls.Add(1)
	close(b.started)
	<-b.release
	if err := ctx.Err(); err != nil {
		b.ctxErrSeen.Store(err)
		return nil, err
	}
	return &openapi.TokenResult{
		AccessToken:  "at-v2-survived-cancel",
		RefreshToken: "rt-v2-survived-cancel",
		ExpiresIn:    7200,
	}, nil
}

func TestTokenManager_CallerCancelMidRefreshStillPersistsNewToken(t *testing.T) {
	database, _, _, store := setupTestEnv(t)
	insertTestAccount(t, database, "acc-cancel", "CancelSafe", string(provider.StatusActiveOpenAPI))

	ref := &blockingRefresher{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	tm := NewTokenManager(TokenManagerConfig{
		Store:          store,
		Refresher:      ref,
		RefreshTimeout: 10 * time.Second,
	})
	if _, err := tm.SaveInitialTokens(context.Background(), "acc-cancel", "900011", &openapi.TokenResult{
		AccessToken:  "at-v1",
		RefreshToken: "rt-v1",
		ExpiresIn:    3600,
	}); err != nil {
		t.Fatalf("SaveInitialTokens: %v", err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var snap1, snap2 TokenSnapshot
	var err1, err2 error

	wg.Add(1)
	go func() {
		defer wg.Done()
		snap1, err1 = tm.Refresh(ctx1, "acc-cancel", 1)
	}()

	// 等待第一个请求已发出上游 RefreshToken，然后取消调用方 ctx1，并同时让第二个协程排队等待。
	<-ref.started
	cancel1()

	wg.Add(1)
	go func() {
		defer wg.Done()
		snap2, err2 = tm.Refresh(context.Background(), "acc-cancel", 1)
	}()

	time.Sleep(15 * time.Millisecond)
	close(ref.release)
	wg.Wait()

	if ref.calls.Load() != 1 {
		t.Fatalf("expected strictly 1 upstream call, got %d", ref.calls.Load())
	}
	if v := ref.ctxErrSeen.Load(); v != nil {
		t.Fatalf("upstream context should be detached from caller cancel, got %v", v)
	}
	if err1 != nil || snap1.TokenVersion != 2 || snap1.AccessToken != "at-v2-survived-cancel" {
		t.Fatalf("caller 1 unexpected result: snap=%+v err=%v", snap1, err1)
	}
	if err2 != nil || snap2.TokenVersion != 2 || snap2.AccessToken != "at-v2-survived-cancel" {
		t.Fatalf("caller 2 unexpected result: snap=%+v err=%v", snap2, err2)
	}

	// 验证新一次性 refresh_token 已完整落盘至 SQLite 与 .enc 备份。
	rec, err := store.GetOpenAPICredential(context.Background(), "acc-cancel")
	if err != nil || rec.TokenVersion != 2 || rec.Payload.RefreshToken != "rt-v2-survived-cancel" {
		t.Fatalf("sqlite did not persist surviving refresh_token: %+v err=%v", rec, err)
	}
	bak, err := store.ReadOpenAPIBackup("acc-cancel")
	if err != nil || bak == nil || bak.TokenVersion != 2 || bak.Payload.RefreshToken != "rt-v2-survived-cancel" {
		t.Fatalf("backup did not persist surviving refresh_token: %+v err=%v", bak, err)
	}
}

func TestPKCEManager_HTTP40199002MarksExpiredAndWipesVerifier(t *testing.T) {
	database, _, _, store := setupTestEnv(t)
	insertTestAccount(t, database, "acc-qr-exp", "QRExpired", string(provider.StatusUnconfigured))

	mux := http.NewServeMux()
	mux.HandleFunc("/open/authDeviceCode", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":1,"code":0,"data":{"uid":"qr-exp-1","time":1700000000,"qrcode":"https://115.com/qr/exp","sign":"sig-exp"}}`))
	})
	mux.HandleFunc("/get/status/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":0,"code":40199002,"message":"qrcode expired"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	oaClient := openapi.NewClient(openapi.Config{
		PassportBaseURL: srv.URL,
		QRCodeBaseURL:   srv.URL,
	})
	tm := NewTokenManager(TokenManagerConfig{Store: store})
	pm := NewPKCEManager(oaClient, tm, 5*time.Minute, nil)

	started, err := pm.Start(context.Background(), "acc-qr-exp", "10019999")
	if err != nil {
		t.Fatalf("PKCE Start failed: %v", err)
	}
	pm.mu.Lock()
	verifierBacking := pm.sessions[started.SessionID].verifier
	pm.mu.Unlock()

	poll, err := pm.Poll(context.Background(), started.SessionID)
	if err != nil {
		t.Fatalf("Poll should map 40199002 to QRStatusExpired without error, got %v", err)
	}
	if poll.Status != QRStatusExpired {
		t.Fatalf("expected QRStatusExpired, got %+v", poll)
	}
	if pm.ActiveSessionCount() != 0 {
		t.Fatalf("expected active PKCE session deleted on 40199002")
	}
	for i, b := range verifierBacking {
		if b != 0 {
			t.Fatalf("expected verifier byte %d zeroed on 40199002, got %d", i, b)
		}
	}
}
